package middleware

import (
	"errors"
	"io"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Huang131/go-manus/api/internal/apperr"
	"github.com/Huang131/go-manus/api/pkg/logger"
	"github.com/Huang131/go-manus/api/pkg/response"
)

const maxRequestBodyBytes = 100 << 20

// RequestBodyLimit 为所有 HTTP 入口设置统一请求体上限，避免服务只依赖 nginx 配置。
func RequestBodyLimit() gin.HandlerFunc {
	return requestBodyLimit(maxRequestBodyBytes)
}

func requestBodyLimit(maxBytes int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.ContentLength > maxBytes {
			response.FromError(c, &http.MaxBytesError{Limit: maxBytes})
			c.Abort()
			return
		}
		if c.Request.Body != nil {
			c.Request.Body = &limitedBody{http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes), c}
		}
		c.Next()
	}
}

// 分块请求可能没有 Content-Length，记录实际超限错误，防止绑定层把它包装成普通参数错误。
type limitedBody struct {
	io.ReadCloser
	ctx *gin.Context
}

func (b *limitedBody) Read(buf []byte) (int, error) {
	n, err := b.ReadCloser.Read(buf)
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		_ = b.ctx.Error(err)
	}
	return n, err
}

// Recovery 错误恢复中间件
func Recovery() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if err := recover(); err != nil {
				// 记录堆栈信息
				logger.ErrorContext(c.Request.Context(), "panic recovered",
					logger.Any("error", err),
					logger.String("stack", string(debug.Stack())),
				)

				response.FromError(c, apperr.Internal("internal server error"))
				c.Abort()
			}
		}()
		c.Next()
	}
}

// Logger 日志中间件
func Logger() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()

		// 请求前
		log := logger.WithContext(c.Request.Context())
		log.Info("request started",
			logger.String("method", c.Request.Method),
			logger.String("path", c.Request.URL.Path),
			logger.String("client_ip", c.ClientIP()),
		)

		// 处理请求
		c.Next()

		// 请求后
		log.Info("request finished",
			logger.String("method", c.Request.Method),
			logger.String("path", c.Request.URL.Path),
			logger.Int("status", c.Writer.Status()),
			logger.Int64("latency_ms", time.Since(start).Milliseconds()),
		)
	}
}

// CORS CORS 中间件
// 当前路由未配置鉴权中间件，CORS 仅负责跨域策略。
// 未列入白名单的跨域请求不返回 Access-Control-Allow-Origin。
// 同时显式放行 SSE 游标和 Run 幂等请求头。
func CORS(allowedOrigins ...string) gin.HandlerFunc {
	config := cors.DefaultConfig()
	if len(allowedOrigins) == 0 {
		allowedOrigins = []string{"http://localhost:3000", "http://127.0.0.1:3000"}
	}
	config.AllowOriginFunc = func(origin string) bool {
		for _, allowed := range allowedOrigins {
			if origin == allowed {
				return true
			}
		}
		return false
	}
	config.AllowCredentials = false
	config.AllowMethods = []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}
	config.AllowHeaders = []string{"Origin", "Content-Type", "Accept", "Authorization", "X-Requested-With", "Last-Event-ID", "Idempotency-Key"}
	config.ExposeHeaders = []string{"Content-Length", "Content-Type", "X-Request-ID"}
	return cors.New(config)
}

// RequestID 请求 ID 中间件
func RequestID() gin.HandlerFunc {
	return func(c *gin.Context) {
		requestID := c.GetHeader("X-Request-ID")
		if requestID == "" {
			requestID = generateRequestID()
		}
		c.Set("request_id", requestID)
		c.Request = c.Request.WithContext(logger.WithRequestID(c.Request.Context(), requestID))
		c.Header("X-Request-ID", requestID)
		c.Next()
	}
}

// generateRequestID 生成请求 ID
func generateRequestID() string {
	return uuid.NewString()
}
