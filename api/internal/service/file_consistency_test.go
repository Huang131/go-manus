package service

import (
	"context"
	"errors"
	"github.com/Huang131/go-manus/api/internal/model"
	"github.com/jackc/pgx/v5/pgconn"
	"strings"
	"testing"
)

type uncertainFileInsert struct {
	MockFileRepository
	committed bool
	duplicate bool
}

func (s *uncertainFileInsert) Create(_ context.Context, f *model.File) error {
	if s.duplicate {
		s.file = &model.File{ID: "old", Key: "old-key", SessionID: f.SessionID, Sha256: f.Sha256}
		return &pgconn.PgError{Code: "23505", ConstraintName: "uq_files_session_sha256"}
	}
	if s.committed {
		s.file = f
	}
	return errors.New("insert acknowledgement lost")
}
func (s *uncertainFileInsert) GetBySessionAndHash(_ context.Context, _, _ string) (*model.File, error) {
	return s.file, nil
}

func TestUploadCompensatesOnlyConfirmedDuplicate(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		committed, duplicate bool
	}{
		{"committed", true, false}, {"unknown", false, false}, {"duplicate", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &uncertainFileInsert{committed: tc.committed, duplicate: tc.duplicate}
			storage := &MockFileStorage{}
			file, err := NewFileService(repo, storage).UploadFile(context.Background(), "s", "test.txt", strings.NewReader("abc"), 3, "text/plain")
			if (err == nil) != (tc.committed || tc.duplicate) {
				t.Fatalf("file=%v err=%v", file, err)
			}
			if tc.duplicate {
				if file.ID != "old" || len(storage.deletedKeys) != 1 || storage.deletedKeys[0] != storage.uploadedKey {
					t.Fatalf("duplicate=%v removed=%v", file, storage.deletedKeys)
				}
			} else if len(storage.deletedKeys) != 0 || len(repo.pendingDeletes) != 0 {
				t.Fatalf("deleted unconfirmed object %v", storage.deletedKeys)
			}
		})
	}
}

// 删除事务完成后即便进程重启，清理器仍应收到这条任务。
type retryDeleteRepo struct {
	MockFileRepository
	pending []string
}

func (r *retryDeleteRepo) Delete(ctx context.Context, id string) error {
	r.pending = []string{r.file.Key}
	return r.MockFileRepository.Delete(ctx, id)
}
func (r *retryDeleteRepo) PendingObjectDeletes(context.Context, int) ([]string, error) {
	return r.pending, nil
}
func (r *retryDeleteRepo) AckObjectDelete(ctx context.Context, key string) error {
	if len(r.pending) > 0 && key == r.pending[0] {
		r.pending = nil
	}
	return nil
}
func TestRetryPendingObjectDeletion(t *testing.T) {
	repo := &retryDeleteRepo{MockFileRepository: MockFileRepository{file: &model.File{ID: "f", Key: "k"}}}
	storage := &MockFileStorage{deleteErr: errors.New("unavailable")}
	if err := NewFileService(repo, storage).DeleteFile(context.Background(), "f"); err != nil {
		t.Fatal(err)
	}
	storage.deleteErr = nil
	if _, err := NewFileCleanupService(repo, storage).CleanExpiredFiles(context.Background(), "24h", 10); err != nil {
		t.Fatal(err)
	}
	if len(repo.pending) != 0 || len(storage.deletedKeys) != 1 || storage.deletedKeys[0] != "k" {
		t.Fatalf("pending=%v deleted=%v", repo.pending, storage.deletedKeys)
	}
}

func TestUploadRetriesConfirmedDuplicateDeletion(t *testing.T) {
	repo := &uncertainFileInsert{duplicate: true}
	s := &MockFileStorage{deleteErr: errors.New("offline")}
	f, err := NewFileService(repo, s).UploadFile(t.Context(), "session", "report.csv", strings.NewReader("abc"), 3, "text/csv")
	if err != nil || f.ID != "old" {
		t.Fatalf("file=%+v err=%v", f, err)
	}
	if len(repo.pendingDeletes) != 1 || repo.pendingDeletes[0] != s.uploadedKey {
		t.Fatalf("missing retry %v", repo.pendingDeletes)
	}
	s.deleteErr = nil
	_, err = NewFileCleanupService(repo, s).CleanExpiredFiles(t.Context(), "24h", 10)
	t.Logf("old=%s temporary=%s removed=%v err=%v", f.Key, s.uploadedKey, s.deletedKeys, err)
	if err != nil || len(repo.pendingDeletes) != 0 || len(s.deletedKeys) != 1 || s.deletedKeys[0] != s.uploadedKey || s.uploadedKey == f.Key {
		t.Error("no cleanup retry of orphan key")
	}
}
