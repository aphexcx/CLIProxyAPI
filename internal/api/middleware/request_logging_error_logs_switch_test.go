package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

func TestRequestLoggingMiddlewareWritesNoErrorLogWhenErrorLogsAreDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const marker = "upstream-address-marker.example"
	for _, disabled := range []bool{false, true} {
		logsDir := t.TempDir()
		logger := logging.NewFileRequestLogger(false, logsDir, "", 10)
		logger.SetErrorLogsDisabled(disabled)
		cfg := &config.Config{}
		baseHandler := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, nil)
		router := gin.New()
		router.Use(RequestLoggingMiddleware(logger))
		router.POST("/v1/messages", func(c *gin.Context) {
			executorCtx := context.WithValue(context.Background(), "gin", c)
			helps.RecordAPIRequest(executorCtx, cfg, helps.UpstreamRequestLog{URL: "https://" + marker + "/v1/messages",
				Method: http.MethodPost, Body: []byte(`{"messages":[{"role":"user","content":"private prompt"}]}`)})
			helps.RecordAPIResponseError(executorCtx, cfg, errors.New("dial tcp "+marker+": connection refused"))
			baseHandler.WriteErrorResponse(c, &interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: errors.New("upstream failed")})
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"messages":[{"role":"user","content":"private prompt"}]}`))
		router.ServeHTTP(httptest.NewRecorder(), req)

		var errorLogs, holding []string
		errWalk := filepath.Walk(logsDir, func(path string, info os.FileInfo, errInfo error) error {
			if errInfo != nil || info.IsDir() {
				return errInfo
			}
			if strings.HasPrefix(info.Name(), "error-") {
				errorLogs = append(errorLogs, path)
			}
			data, errRead := os.ReadFile(path)
			if errRead == nil && (strings.Contains(string(data), marker) || strings.Contains(string(data), "private prompt")) {
				holding = append(holding, path)
			}
			return errRead
		})
		if errWalk != nil {
			t.Fatal(errWalk)
		}
		if !disabled {
			if len(errorLogs) != 1 {
				t.Fatalf("with error logs on, %d error logs were written; want today's one", len(errorLogs))
			}
			continue
		}
		if len(errorLogs) != 0 || len(holding) != 0 {
			t.Fatalf("with error logs off: error logs %v, files holding the prompt or address %v; want none", errorLogs, holding)
		}
	}
}
