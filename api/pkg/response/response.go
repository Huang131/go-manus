package response

import (
	"context"
	"errors"
	"net/http"

	"github.com/Huang131/go-manus/api/internal/apperr"
	"github.com/Huang131/go-manus/api/pkg/logger"
	"github.com/gin-gonic/gin"
)

// Response 统一响应结构
type Response struct {
	Code int         `json:"code"`
	Msg  string      `json:"msg"`
	Data interface{} `json:"data"`
}

// TotalResponse 带总数的响应结构
type TotalResponse struct {
	Code  int         `json:"code"`
	Msg   string      `json:"msg"`
	Data  interface{} `json:"data"`
	Total int         `json:"total"`
}

// Success 成功响应
func Success(c *gin.Context, data interface{}) {
	c.JSON(http.StatusOK, Response{
		Code: 0,
		Msg:  "success",
		Data: data,
	})
}

// SuccessWithMsg 带消息的成功响应
func SuccessWithMsg(c *gin.Context, msg string, data interface{}) {
	c.JSON(http.StatusOK, Response{
		Code: 0,
		Msg:  msg,
		Data: data,
	})
}

// SuccessWithTotal 带总数的成功响应
func SuccessWithTotal(c *gin.Context, data interface{}, total int) {
	c.JSON(http.StatusOK, TotalResponse{
		Code:  0,
		Msg:   "success",
		Data:  data,
		Total: total,
	})
}

// FromError 将业务错误映射为统一响应。
func FromError(c *gin.Context, err error) {
	if err == nil {
		Success(c, nil)
		return
	}

	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) || (c.Errors.Last() != nil && errors.As(c.Errors.Last().Err, &tooLarge)) {
		c.JSON(http.StatusRequestEntityTooLarge, Response{Code: http.StatusRequestEntityTooLarge, Msg: "request body too large"})
		return
	}

	// 会话不存在（写操作命中 0 行）：映射 404，避免落成 500
	if errors.Is(err, apperr.ErrSessionNotFound) {
		c.JSON(http.StatusNotFound, Response{
			Code: http.StatusNotFound,
			Msg:  "会话不存在",
			Data: nil,
		})
		return
	}

	var ae *apperr.Error
	// 只在服务端关联具体原因和请求 ID，客户端沿用原有业务响应。
	if !errors.As(err, &ae) || ae.Status() >= http.StatusInternalServerError {
		ctx := context.Background()
		if c.Request != nil {
			ctx = c.Request.Context()
		}
		logger.ErrorContext(ctx, "HTTP 请求处理失败", logger.String("route", c.FullPath()), logger.Err(err))
	}
	if ae != nil {
		c.JSON(ae.Status(), Response{
			Code: ae.Code(),
			Msg:  ae.Msg,
			Data: nil,
		})
		return
	}

	c.JSON(http.StatusInternalServerError, Response{
		Code: http.StatusInternalServerError,
		Msg:  "internal server error",
		Data: nil,
	})
}
