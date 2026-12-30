package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	toolspkg "github.com/Huang131/go-manus/api/internal/agent/tools"
	"github.com/Huang131/go-manus/api/internal/apperr"
	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/Huang131/go-manus/api/internal/repository"
	"github.com/Huang131/go-manus/api/pkg/logger"
	"github.com/google/uuid"
)

// ErrStorageUnavailable 表示存储服务不可用
var ErrStorageUnavailable = errors.New("storage unavailable")

// FileService 文件服务接口
type FileService interface {
	UploadFile(ctx context.Context, sessionID, filename string, reader io.Reader, size int64, contentType string) (*model.File, error)
	DownloadFile(ctx context.Context, id string) (*model.File, io.ReadCloser, error)
	DownloadFileForSession(ctx context.Context, sessionID, id string) (*model.File, io.ReadCloser, error)
	GetFileInfo(ctx context.Context, id string) (*model.File, error)
	GetFileInfoForSession(ctx context.Context, sessionID, id string) (*model.File, error)
	DeleteFile(ctx context.Context, id string) error
}

// AttachmentReaderAdapter 将文件服务以最小接口暴露给原生附件工具。
type AttachmentReaderAdapter struct{ Service FileService }

func (a AttachmentReaderAdapter) DownloadAttachment(ctx context.Context, sessionID, id string) (toolspkg.AttachmentInfo, io.ReadCloser, error) {
	if a.Service == nil {
		return toolspkg.AttachmentInfo{}, nil, ErrStorageUnavailable
	}
	file, reader, err := a.Service.DownloadFileForSession(ctx, sessionID, id)
	if err != nil {
		return toolspkg.AttachmentInfo{}, nil, err
	}
	return toolspkg.AttachmentInfo{ID: file.ID, Filename: file.Filename, MimeType: file.MimeType}, reader, nil
}

// FileStorage 对象存储接口，抽象底层存储实现。
type FileStorage interface {
	Upload(ctx context.Context, key string, reader io.Reader, size int64, contentType string) error
	Download(ctx context.Context, key string) (io.ReadCloser, error)
	Delete(ctx context.Context, key string) error
	GetURL(ctx context.Context, key string) (string, error)
}

// DefaultFileService 文件服务默认实现
type DefaultFileService struct {
	repo    repository.FileRepository
	storage FileStorage
}

// NewFileService 创建文件服务
func NewFileService(repo repository.FileRepository, storage FileStorage) FileService {
	return &DefaultFileService{
		repo:    repo,
		storage: storage,
	}
}

// UploadFile 上传文件
func (s *DefaultFileService) UploadFile(ctx context.Context, sessionID, filename string, reader io.Reader, size int64, contentType string) (*model.File, error) {
	if s.storage == nil {
		return nil, fmt.Errorf("%w: cannot upload file without storage", ErrStorageUnavailable)
	}

	fileID := uuid.New().String()
	ext := filepath.Ext(filename)
	key := "files/" + sessionID + "/" + fileID + ext

	// 流式计算内容哈希：TeeReader 在上传的同时喂给 sha256，无需二次读取
	hasher := sha256.New()
	tee := io.TeeReader(reader, hasher)

	if err := s.storage.Upload(ctx, key, tee, size, contentType); err != nil {
		return nil, err
	}
	contentHash := hex.EncodeToString(hasher.Sum(nil))

	file := &model.File{
		ID:        fileID,
		SessionID: sessionID,
		Filename:  filename,
		Filepath:  key,
		Key:       key,
		Extension: ext,
		MimeType:  contentType,
		Size:      size,
		Sha256:    contentHash,
		CreatedAt: time.Now(),
	}

	if err := s.repo.Create(ctx, file); err != nil {
		// INSERT 已经提交也可能丢失响应。回查同一对象时，绝不能清理它。
		existing, lookupErr := s.repo.GetBySessionAndHash(ctx, sessionID, contentHash)
		if lookupErr == nil && existing != nil {
			if existing.ID == file.ID && existing.Key == key {
				return existing, nil
			}
			if existing.ID != file.ID && existing.Key != key && repository.IsDuplicateFileContent(err) {
				// 此对象没有对应的 files 行，先登记，避免删除失败后清理器找不到它。
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				if queueErr := s.repo.EnqueueObjectDelete(cleanupCtx, key); queueErr != nil {
					logger.Warn("登记重复对象清理失败", logger.String("key", key), logger.Err(queueErr))
					if deleteErr := s.storage.Delete(cleanupCtx, key); deleteErr != nil {
						logger.Warn("重复对象需人工核对", logger.String("key", key), logger.Err(deleteErr))
					}
				} else {
					deleteQueuedObject(cleanupCtx, s.repo, s.storage, key)
				}
				return existing, nil
			}
		}
		logger.Warn("文件记录写入结果未确认，保留上传对象待核对", logger.String("key", key), logger.Err(err))
		return nil, err
	}

	return file, nil
}

// DownloadFile 下载文件
func (s *DefaultFileService) DownloadFile(ctx context.Context, id string) (*model.File, io.ReadCloser, error) {
	return s.downloadFile(ctx, s.repo.GetByID, id)
}

// DownloadFileForSession 只允许下载指定会话拥有的文件。
func (s *DefaultFileService) DownloadFileForSession(ctx context.Context, sessionID, id string) (*model.File, io.ReadCloser, error) {
	return s.downloadFile(ctx, func(ctx context.Context, id string) (*model.File, error) {
		return s.repo.GetBySessionAndID(ctx, sessionID, id)
	}, id)
}

func (s *DefaultFileService) downloadFile(ctx context.Context, lookup func(context.Context, string) (*model.File, error), id string) (*model.File, io.ReadCloser, error) {
	file, err := lookup(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if file == nil {
		return nil, nil, apperr.NotFound("文件不存在")
	}

	if s.storage == nil {
		return nil, nil, fmt.Errorf("%w: cannot download file without storage", ErrStorageUnavailable)
	}
	reader, err := s.storage.Download(ctx, file.Key)
	return file, reader, err
}

// GetFileInfo 获取文件信息
func (s *DefaultFileService) GetFileInfo(ctx context.Context, id string) (*model.File, error) {
	return s.getFileInfo(ctx, s.repo.GetByID, id)
}

// GetFileInfoForSession 只返回指定会话拥有的文件元数据。
func (s *DefaultFileService) GetFileInfoForSession(ctx context.Context, sessionID, id string) (*model.File, error) {
	return s.getFileInfo(ctx, func(ctx context.Context, id string) (*model.File, error) {
		return s.repo.GetBySessionAndID(ctx, sessionID, id)
	}, id)
}

func (s *DefaultFileService) getFileInfo(ctx context.Context, lookup func(context.Context, string) (*model.File, error), id string) (*model.File, error) {
	file, err := lookup(ctx, id)
	if err != nil {
		return nil, err
	}
	if file == nil {
		return nil, apperr.NotFound("文件不存在")
	}
	return file, nil
}

// DeleteFile 删除文件
func (s *DefaultFileService) DeleteFile(ctx context.Context, id string) error {
	file, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if file == nil {
		return apperr.NotFound("文件不存在")
	}

	// 仓储原子删除元数据并登记待删 Key。快速路径失败时保留任务，等待定时器重试。
	if err := s.repo.Delete(ctx, id); err != nil {
		return err
	}
	if s.storage != nil && file.Key != "" {
		deleteQueuedObject(ctx, s.repo, s.storage, file.Key)
	}
	return nil
}

func deleteQueuedObject(ctx context.Context, repo repository.FileRepository, storage FileStorage, key string) {
	if err := storage.Delete(ctx, key); err != nil {
		logger.Warn("对象删除失败，等待重试", logger.String("key", key), logger.Err(err))
		return
	}
	if err := repo.AckObjectDelete(ctx, key); err != nil {
		logger.Warn("确认对象删除失败，等待重试", logger.String("key", key), logger.Err(err))
	}
}
