package middleware

import (
	"github.com/Huang131/go-manus/api/internal/apperr"
	"github.com/Huang131/go-manus/api/pkg/response"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/gin-gonic/gin"
)

func setupTestEngine() *gin.Engine {
	gin.SetMode(gin.TestMode)
	return gin.New()
}

func TestRecovery_PanicReturns500(t *testing.T) {
	engine := setupTestEngine()
	engine.Use(Recovery())
	engine.GET("/panic", func(c *gin.Context) {
		panic("boom")
	})

	req := httptest.NewRequest(http.MethodGet, "/panic", nil)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("Recovery() status = %d, want %d", w.Code, http.StatusInternalServerError)
	}
}

func TestRecovery_NoPanicPassesThrough(t *testing.T) {
	engine := setupTestEngine()
	engine.Use(Recovery())
	engine.GET("/ok", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	req := httptest.NewRequest(http.MethodGet, "/ok", nil)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Recovery() passthrough status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestLogger_PassesThrough(t *testing.T) {
	engine := setupTestEngine()
	engine.Use(Logger())
	engine.GET("/ok", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	req := httptest.NewRequest(http.MethodGet, "/ok", nil)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Logger() status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestCORS_PreflightOptions(t *testing.T) {
	engine := setupTestEngine()
	engine.Use(CORS())
	engine.GET("/data", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	req := httptest.NewRequest(http.MethodOptions, "/data", nil)
	// Origin 必须与请求 Host 不同，否则 cors 视为同源请求直接放行
	req.Header.Set("Origin", "http://localhost:3000")
	req.Header.Set("Access-Control-Request-Method", "GET")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Errorf("CORS() preflight status = %d, want %d", w.Code, http.StatusNoContent)
	}
	if origin := w.Header().Get("Access-Control-Allow-Origin"); origin != "http://localhost:3000" {
		t.Errorf("CORS() Access-Control-Allow-Origin = %q, want local UI", origin)
	}
}

func TestCORS_AllowedHeader(t *testing.T) {
	engine := setupTestEngine()
	engine.Use(CORS())
	engine.GET("/data", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	req := httptest.NewRequest(http.MethodOptions, "/data", nil)
	req.Header.Set("Origin", "http://localhost:3000")
	req.Header.Set("Access-Control-Request-Method", "GET")
	req.Header.Set("Access-Control-Request-Headers", "Last-Event-ID")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Errorf("CORS() Last-Event-ID preflight status = %d, want %d", w.Code, http.StatusNoContent)
	}
}

func TestCORS_AllowsIdempotencyKeyHeader(t *testing.T) {
	engine := setupTestEngine()
	engine.Use(CORS())
	engine.GET("/data", func(c *gin.Context) { c.Status(http.StatusOK) })

	req := httptest.NewRequest(http.MethodOptions, "/data", nil)
	req.Header.Set("Origin", "http://localhost:3000")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	req.Header.Set("Access-Control-Request-Headers", "Idempotency-Key")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Fatalf("CORS() Idempotency-Key preflight status = %d, want %d", w.Code, http.StatusNoContent)
	}
	if headers := w.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(strings.ToLower(headers), "idempotency-key") {
		t.Fatalf("Access-Control-Allow-Headers = %q, want Idempotency-Key", headers)
	}
}

func TestRequestBodyLimitRejectsOversizedRequest(t *testing.T) {
	engine := setupTestEngine()
	engine.Use(requestBodyLimit(4))
	calls := 0
	engine.POST("/data", func(c *gin.Context) {
		calls++
		body, err := io.ReadAll(c.Request.Body)
		if err != nil {
			response.FromError(c, apperr.BadRequest("invalid payload"))
			return
		}
		c.Data(http.StatusOK, "text/plain", body)
	})
	for _, tc := range []struct {
		body        string
		length      int64
		want, calls int
	}{
		{"12345", 5, 413, 0}, {"12345", -1, 413, 1}, {"1234", 4, 200, 2},
	} {
		req := httptest.NewRequest(http.MethodPost, "/data", strings.NewReader(tc.body))
		req.ContentLength = tc.length
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if w.Code != tc.want || calls != tc.calls || (w.Code == 413 && !strings.Contains(w.Body.String(), `"code":413`)) {
			t.Fatalf("length=%d got %d %s, handler calls=%d", tc.length, w.Code, w.Body.String(), calls)
		}
	}
}

func TestCORSExplicitOriginsReplaceDefaults(t *testing.T) {
	engine := setupTestEngine()
	engine.Use(CORS("https://ui.example.org"))
	engine.POST("/data", func(c *gin.Context) { c.Status(http.StatusOK) })
	for origin, want := range map[string]int{"https://ui.example.org": 200, "http://localhost:3000": 403, "https://untrusted.example.org": 403} {
		req := httptest.NewRequest(http.MethodPost, "/data", nil)
		req.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("origin %q: got %d want %d", origin, w.Code, want)
		}
	}
}

func TestCORS_SameOriginNotCorsRequest(t *testing.T) {
	// Origin 与 Host 相同 → cors 视为同源请求，不做任何处理，正常路由
	engine := setupTestEngine()
	engine.Use(CORS())
	engine.GET("/data", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	req := httptest.NewRequest(http.MethodGet, "/data", nil)
	req.Header.Set("Origin", "http://example.com") // httptest.NewRequest 默认 Host 即 example.com
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("CORS() same-origin status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestRequestID_PropagatesIncomingHeader(t *testing.T) {
	engine := setupTestEngine()
	engine.Use(RequestID())

	var gotRequestID string
	engine.GET("/echo", func(c *gin.Context) {
		gotRequestID = c.GetString("request_id")
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	req := httptest.NewRequest(http.MethodGet, "/echo", nil)
	req.Header.Set("X-Request-ID", "client-supplied-id")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	if gotRequestID != "client-supplied-id" {
		t.Errorf("RequestID() context value = %q, want client-supplied-id", gotRequestID)
	}
	if hdr := w.Header().Get("X-Request-ID"); hdr != "client-supplied-id" {
		t.Errorf("RequestID() response header = %q, want client-supplied-id", hdr)
	}
}

func TestRequestID_GeneratesWhenMissing(t *testing.T) {
	engine := setupTestEngine()
	engine.Use(RequestID())

	var gotRequestID string
	engine.GET("/echo", func(c *gin.Context) {
		gotRequestID = c.GetString("request_id")
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	req := httptest.NewRequest(http.MethodGet, "/echo", nil)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	if gotRequestID == "" {
		t.Error("RequestID() context value is empty, want generated id")
	}
	if hdr := w.Header().Get("X-Request-ID"); hdr == "" {
		t.Error("RequestID() response header is empty, want generated id")
	}
	if hdr := w.Header().Get("X-Request-ID"); hdr != gotRequestID {
		t.Errorf("RequestID() response header = %q, want %q (same as context)", hdr, gotRequestID)
	}
}

func TestGenerateRequestID_NonEmpty(t *testing.T) {
	id := generateRequestID()
	if id == "" {
		t.Error("generateRequestID() returned empty string")
	}
	if _, err := uuid.Parse(id); err != nil {
		t.Fatalf("generateRequestID() = %q, want UUID: %v", id, err)
	}
}
