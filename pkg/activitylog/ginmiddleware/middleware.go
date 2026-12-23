package ginmiddleware

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/PayRam/activity-log/internal/middleware"
	activitylog "github.com/PayRam/activity-log/pkg/activitylog"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Context keys stored on gin.Context.
const (
	ContextKeySessionID      = "activitylog_session_id"
	ContextKeyRequestBody    = "activitylog_request_body"
	ContextKeyLibraryEnabled = "activitylog_library_enabled"
)

// CapturedResponse contains response details captured by middleware.
type CapturedResponse struct {
	StatusCode int
	Body       string
}

// Config configures the Gin middleware.
type Config struct {
	Client *activitylog.Client
	Logger *zap.Logger

	CaptureRequestBody  bool
	CaptureResponseBody bool
	MaxBodyBytes        int64
	Redact              func([]byte) []byte
	ResponseRedact      func([]byte) []byte

	SkipPaths             []string
	SkipResponseBodyPaths []string
	Skip                  func(*gin.Context) bool
	// ShouldSave decides, once the handler is done, whether the request is
	// saved. With it set nothing is written before the handler runs, so a
	// request it refuses costs no database work. Nil saves every request. A
	// request whose handler panics is asked about with status 500.
	ShouldSave func(c *gin.Context, statusCode int) bool

	SessionIDHeader string
	SessionIDFunc   func(*gin.Context) string
	IPExtractor     func(*gin.Context) string

	CreateEnricher func(*gin.Context, *activitylog.CreateRequest)
	UpdateEnricher func(*gin.Context, *activitylog.UpdateRequest, *CapturedResponse)
	GeoLookup      *activitylog.GeoLookup

	Async   bool
	OnError func(error)
}

// saveTimeout bounds saving a request after its handler, with ShouldSave set.
const saveTimeout = 10 * time.Second

// Middleware returns a Gin middleware that logs activity log.
// When called without args, it uses the package default config set by SetDefaultConfig.
func Middleware(configs ...Config) gin.HandlerFunc {
	cfg := resolveConfig(configs)
	if cfg.Client == nil {
		return func(c *gin.Context) { c.Next() }
	}

	logger := cfg.Logger
	if logger == nil {
		logger, _ = zap.NewProduction()
	}

	maxBytes := middleware.NormalizeMaxBodyBytes(cfg.MaxBodyBytes)
	skipPaths := make(map[string]struct{}, len(cfg.SkipPaths))
	for _, p := range cfg.SkipPaths {
		skipPaths[p] = struct{}{}
	}

	return func(c *gin.Context) {
		if _, ok := skipPaths[c.Request.URL.Path]; ok {
			c.Next()
			return
		}
		if cfg.Skip != nil && cfg.Skip(c) {
			c.Next()
			return
		}

		sessionID := resolveSessionID(cfg, c)
		c.Set(ContextKeySessionID, sessionID)
		c.Set(ContextKeyLibraryEnabled, true)
		ctx := context.WithValue(c.Request.Context(), middlewareContextKeySessionID, sessionID)
		ctx = activitylog.WithSessionID(ctx, sessionID)
		c.Request = c.Request.WithContext(ctx)

		requestBody, err := readRequestBody(cfg, c, maxBytes)
		if err != nil {
			handleError(cfg, logger, err)
		}
		if requestBody != nil {
			c.Set(ContextKeyRequestBody, *requestBody)
		}

		ip := resolveIP(cfg, c)
		userAgent := c.Request.UserAgent()
		referer := c.Request.Referer()

		createReq := activitylog.CreateRequest{
			SessionID:   sessionID,
			Method:      c.Request.Method,
			Endpoint:    c.Request.URL.Path,
			APIAction:   activitylog.APIAction(middleware.MethodToAction(c.Request.Method)),
			APIStatus:   activitylog.APIStatusSuccess,
			RequestBody: requestBody,
		}

		if ip != "" {
			createReq.IPAddress = &ip
			if cfg.GeoLookup != nil && cfg.ShouldSave == nil {
				activitylog.EnrichCreateRequestWithLocation(&createReq, cfg.GeoLookup.Lookup(ip))
			}
		}
		if userAgent != "" {
			createReq.UserAgent = &userAgent
		}
		if referer != "" {
			createReq.Referer = &referer
		}

		if cfg.CreateEnricher != nil && cfg.ShouldSave == nil {
			cfg.CreateEnricher(c, &createReq)
		}

		created := true
		if cfg.ShouldSave != nil {
			// Saved after the handler, below.
		} else if cfg.Async {
			go func() {
				_, err := cfg.Client.CreateActivityLogs(context.Background(), createReq)
				if err != nil {
					handleError(cfg, logger, err)
				}
			}()
		} else {
			if _, err := cfg.Client.CreateActivityLogs(ctx, createReq); err != nil {
				handleError(cfg, logger, err)
				created = false
			}
		}

		recorder := newGinBodyWriter(c.Writer, maxBytes, cfg.CaptureResponseBody)
		c.Writer = recorder

		if cfg.ShouldSave == nil {
			c.Next()
			if created || cfg.Async {
				saveUpdate(ctx, cfg, logger, c, sessionID, requestBody, recorder, recorder.Status())
			}
			return
		}

		saveIfWanted := func(status int) {
			if !cfg.ShouldSave(c, status) {
				return
			}
			// A caller who hangs up cancels the request's context; what they
			// did is still saved.
			saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
			defer cancel()
			if ip != "" && cfg.GeoLookup != nil {
				activitylog.EnrichCreateRequestWithLocation(&createReq, cfg.GeoLookup.Lookup(ip))
			}
			if cfg.CreateEnricher != nil {
				cfg.CreateEnricher(c, &createReq)
			}
			if _, err := cfg.Client.CreateActivityLogs(saveCtx, createReq); err != nil {
				handleError(cfg, logger, err)
				return
			}
			saveUpdate(saveCtx, cfg, logger, c, sessionID, requestBody, recorder, status)
		}
		defer func() {
			if r := recover(); r != nil {
				saveIfWanted(http.StatusInternalServerError)
				panic(r)
			}
		}()
		c.Next()
		saveIfWanted(recorder.Status())
	}
}

// saveUpdate completes the request's entry with what the handler answered.
func saveUpdate(ctx context.Context, cfg Config, logger *zap.Logger, c *gin.Context, sessionID string, requestBody *string, recorder *ginBodyWriter, status int) {
	apiStatus := activitylog.APIStatus(middleware.StatusToAPIStatus(status))
	method := c.Request.Method
	endpoint := c.Request.URL.Path
	statusCode := activitylog.HTTPStatusCode(status)
	updateReq := activitylog.UpdateRequest{
		SessionID:   sessionID,
		Method:      &method,
		Endpoint:    &endpoint,
		APIStatus:   &apiStatus,
		StatusCode:  &statusCode,
		RequestBody: requestBody,
	}
	body := ""
	contentType := c.Writer.Header().Get("Content-Type")
	if cfg.CaptureResponseBody && middleware.ShouldCaptureResponseBody(contentType, endpoint, cfg.SkipResponseBodyPaths) {
		body = redactResponseBody(cfg, recorder.Body())
		if body != "" {
			updateReq.ResponseBody = &body
		}
	}

	captured := &CapturedResponse{StatusCode: status, Body: body}
	if cfg.UpdateEnricher != nil {
		cfg.UpdateEnricher(c, &updateReq, captured)
	}

	if cfg.Async {
		go func() {
			_, err := cfg.Client.UpdateActivityLogSessionID(context.Background(), updateReq)
			if err != nil {
				handleError(cfg, logger, err)
			}
		}()
		return
	}

	if _, err := cfg.Client.UpdateActivityLogSessionID(ctx, updateReq); err != nil {
		handleError(cfg, logger, err)
	}
}

type contextKey string

const middlewareContextKeySessionID contextKey = "activitylog_session_id"

func resolveSessionID(cfg Config, c *gin.Context) string {
	if cfg.SessionIDFunc != nil {
		if id := cfg.SessionIDFunc(c); id != "" {
			return id
		}
	}
	if cfg.SessionIDHeader != "" {
		if id := strings.TrimSpace(c.GetHeader(cfg.SessionIDHeader)); id != "" {
			return id
		}
	}
	return uuid.NewString()
}

func resolveIP(cfg Config, c *gin.Context) string {
	if cfg.IPExtractor != nil {
		return cfg.IPExtractor(c)
	}
	return c.ClientIP()
}

func resolveConfig(configs []Config) Config {
	if len(configs) > 0 {
		return configs[0]
	}
	if cfg, ok := loadDefaultConfig(); ok {
		return cfg
	}
	return Config{}
}

func readRequestBody(cfg Config, c *gin.Context, maxBytes int64) (*string, error) {
	if !cfg.CaptureRequestBody {
		return nil, nil
	}
	return middleware.ReadRequestBody(c.Request, maxBytes, cfg.Redact)
}

func redactResponseBody(cfg Config, body string) string {
	if body == "" {
		return body
	}
	if cfg.ResponseRedact == nil {
		return body
	}
	redacted := cfg.ResponseRedact([]byte(body))
	if redacted == nil {
		return body
	}
	return string(redacted)
}

func handleError(cfg Config, logger *zap.Logger, err error) {
	if err == nil {
		return
	}
	if cfg.OnError != nil {
		cfg.OnError(err)
		return
	}
	if logger != nil {
		logger.Error("activitylog middleware error", zap.Error(err))
	}
}

// gin body writer

type ginBodyWriter struct {
	gin.ResponseWriter
	status  int
	capture *middleware.BodyCapture
}

func newGinBodyWriter(w gin.ResponseWriter, maxBodyBytes int64, captureBody bool) *ginBodyWriter {
	var capture *middleware.BodyCapture
	if captureBody {
		capture = middleware.NewBodyCapture(maxBodyBytes)
	}
	return &ginBodyWriter{ResponseWriter: w, capture: capture}
}

func (w *ginBodyWriter) WriteHeader(statusCode int) {
	w.status = statusCode
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *ginBodyWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.capture != nil {
		w.capture.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

func (w *ginBodyWriter) WriteString(s string) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.capture != nil {
		w.capture.Write([]byte(s))
	}
	return w.ResponseWriter.WriteString(s)
}

func (w *ginBodyWriter) Status() int {
	if w.status == 0 {
		if w.ResponseWriter != nil {
			if status := w.ResponseWriter.Status(); status != 0 {
				return status
			}
		}
		return http.StatusOK
	}
	return w.status
}

func (w *ginBodyWriter) Body() string {
	if w.capture == nil {
		return ""
	}
	return w.capture.String()
}
