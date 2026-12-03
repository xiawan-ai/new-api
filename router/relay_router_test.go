package router

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/plugins"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListModelsSupportsOpenAIAndGeminiAuthentication(t *testing.T) {
	setupRelayRouterTestDB(t)

	user := model.User{
		Username: "models-user",
		Status:   common.UserStatusEnabled,
		Group:    "default",
		Quota:    100,
	}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		UserId:         user.Id,
		Key:            "modelstestkey",
		Status:         common.TokenStatusEnabled,
		ExpiredTime:    -1,
		UnlimitedQuota: true,
	}).Error)

	engine := gin.New()
	SetRelayRouter(engine)

	tests := []struct {
		name           string
		path           string
		headerName     string
		expectedObject string
		expectedField  string
	}{
		{
			name:           "OpenAI bearer token",
			path:           "/v1/models",
			headerName:     "Authorization",
			expectedObject: "list",
			expectedField:  "data",
		},
		{
			name:          "Gemini API key header",
			path:          "/v1/models",
			headerName:    "x-goog-api-key",
			expectedField: "models",
		},
		{
			name:          "Gemini API key query",
			path:          "/v1/models?key=modelstestkey",
			expectedField: "models",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, test.path, nil)
			if test.headerName != "" {
				value := "modelstestkey"
				if test.headerName == "Authorization" {
					value = "Bearer " + value
				}
				request.Header.Set(test.headerName, value)
			}

			engine.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusOK, recorder.Code)
			var payload map[string]any
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
			assert.Contains(t, payload, test.expectedField)
			assert.NotContains(t, payload, "error")
			if test.expectedObject != "" {
				assert.Equal(t, test.expectedObject, payload["object"])
			}
		})
	}
}

func TestGeminiRelayHandsLongRunningPredictionToPluginRoute(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, i18n.Init())
	user := model.User{Username: "veo-user", Status: common.UserStatusEnabled, Group: "default", Quota: 100}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{UserId: user.Id, Key: "veotestkey", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}).Error)

	engine := gin.New()
	SetRelayRouter(engine)
	source, err := plugins.Source("google")
	require.NoError(t, err)
	registry := jsplugin.NewRegistry()
	_, err = registry.RegisterFactory(source, jsplugin.Options{Key: "google"})
	require.NoError(t, err)
	// The plugin route authenticates as in production, then names itself.
	handlers := func(generation *jsplugin.RoutingGeneration, group jsplugin.RouteGroup) []gin.HandlerFunc {
		production := productionPluginRouteHandlers(generation, group)
		return []gin.HandlerFunc{production[0], production[1], production[2], func(c *gin.Context) {
			c.String(http.StatusOK, "plugin %s for user %d", group.Bindings[0].Plugin.Meta.Key, c.GetInt("id"))
		}}
	}
	require.NoError(t, registry.SetGenerationPreparer(newPluginGenerationBuilder(engine.Routes(), nil, handlers).prepare))
	require.Empty(t, registry.RoutingErrors())
	previousRegistry := defaultPluginDispatcher.registry
	defaultPluginDispatcher.registry = registry
	t.Cleanup(func() { defaultPluginDispatcher.registry = previousRegistry })
	engine.NoRoute(defaultPluginDispatcher.dispatch)

	for _, testCase := range []struct {
		method   string
		path     string
		toPlugin bool
	}{
		{method: http.MethodPost, path: "/v1beta/models/veo-3.1-generate-preview:predictLongRunning", toPlugin: true},
		{method: http.MethodGet, path: "/v1beta/models/veo-3.1-generate-preview/operations/task_sample", toPlugin: true},
		{method: http.MethodPost, path: "/v1beta/models/gemini-2.5-flash:generateContent"},
	} {
		t.Run(testCase.path, func(t *testing.T) {
			request := httptest.NewRequest(testCase.method, testCase.path, strings.NewReader(`{}`))
			request.Header.Set("x-goog-api-key", "veotestkey")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)

			if testCase.toPlugin {
				assert.Equal(t, fmt.Sprintf("plugin google for user %d", user.Id), recorder.Body.String())
				return
			}
			// The relay looks for a Gemini channel serving the model; there is none.
			assert.Equal(t, http.StatusServiceUnavailable, recorder.Code)
			assert.Contains(t, recorder.Body.String(), `"code":"model_not_found"`)
		})
	}
}

func TestChatRelayRequestTiming(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previousTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 5
	var logs bytes.Buffer
	previousWriter := gin.DefaultWriter
	gin.DefaultWriter = &logs
	t.Cleanup(func() {
		constant.StreamingTimeout = previousTimeout
		gin.DefaultWriter = previousWriter
	})

	const payload = `{"model":"timing-fixture","stream":true,"messages":[{"role":"user","content":"private-prompt-fixture"}]}`
	const firstFrame = `{"id":"fixture","model":"timing-fixture","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"private-reasoning-fixture"}}]}`
	const answerFrame = `{"id":"fixture","model":"timing-fixture","choices":[{"index":0,"delta":{"content":"private-answer-fixture"}}]}`
	const usageFrame = `{"id":"fixture","model":"timing-fixture","choices":[],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, payload, string(body))
		assert.Empty(t, r.Header.Get("Content-Encoding"))
		if r.URL.Path == "/unavailable" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, ": keepalive\n\ndata: %s\n\n", firstFrame)
		if r.URL.Path != "/no-text" {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", answerFrame)
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", usageFrame)
	}))
	t.Cleanup(upstream.Close)

	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	_, err := io.WriteString(gz, payload)
	require.NoError(t, err)
	require.NoError(t, gz.Close())

	var baseline string
	for _, tc := range []struct {
		name, enabled, path, target string
		wantLog, wantText           bool
	}{
		{"disabled", "false", "/v1/chat/completions", "/text", false, true},
		{"enabled", "true", "/v1/chat/completions", "/text", true, true},
		{"no text", "true", "/v1/chat/completions", "/no-text", true, false},
		{"other endpoint", "true", "/v1/completions", "/text", false, true},
		{"invalid setting", "invalid", "/v1/chat/completions", "/text", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("RELAY_REQUEST_TIMING_ENABLED", tc.enabled)
			logs.Reset()
			engine := gin.New()
			engine.Use(middleware.RequestId())
			if timing := middleware.RelayRequestTimings(); timing != nil {
				engine.Use(timing)
			}
			engine.Use(middleware.DecompressRequestMiddleware(), middleware.BodyStorageCleanup())
			engine.POST(tc.path, func(c *gin.Context) {
				storage, err := common.GetBodyStorage(c)
				require.NoError(t, err)
				for i, suffix := range []string{"/unavailable", tc.target} {
					body, err := storage.NewReader()
					require.NoError(t, err)
					req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, upstream.URL+suffix, body)
					require.NoError(t, err)
					req.ContentLength = storage.Size()
					req.Header.Set("Authorization", "Bearer private-upstream-fixture")
					info := &relaycommon.RelayInfo{
						IsStream:           true,
						RelayFormat:        types.RelayFormatOpenAI,
						ShouldIncludeUsage: true,
						DisablePing:        true,
						ChannelMeta:        &relaycommon.ChannelMeta{ChannelId: i + 1, UpstreamModelName: "timing-fixture"},
					}
					resp, err := channel.DoRequest(c, req, info)
					require.NoError(t, err)
					if i == 0 {
						require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
						require.NoError(t, resp.Body.Close())
						continue
					}
					usage, relayErr := openai.OaiStreamHandler(c, info, resp)
					require.Nil(t, relayErr)
					require.NotNil(t, usage)
					assert.Equal(t, 3, usage.TotalTokens)
				}
			})
			req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(compressed.Bytes()))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Content-Encoding", "gzip")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)

			require.Equal(t, http.StatusOK, w.Code)
			assert.Contains(t, w.Body.String(), "data: [DONE]")
			if tc.name == "disabled" {
				baseline = w.Body.String()
			}
			if tc.wantText {
				assert.Equal(t, baseline, w.Body.String(), "timing must leave the SSE wire unchanged")
			}

			if !tc.wantLog {
				assert.NotContains(t, logs.String(), "relay_request_timing ")
				return
			}
			var sample ojson.Result
			for line := range strings.SplitSeq(logs.String(), "\n") {
				if _, event, ok := strings.Cut(line, " | relay_request_timing "); ok {
					require.False(t, sample.Exists(), "only one timing record per request")
					assert.Contains(t, line, w.Header().Get(common.RequestIdKey))
					assert.NotContains(t, line, "private-")
					sample = ojson.Parse(event)
				}
			}
			require.True(t, sample.IsObject())
			assert.Equal(t, int64(compressed.Len()), sample.Get("ingress_wire_bytes").Int())
			assert.Equal(t, int64(len(payload)), sample.Get("ingress_decoded_bytes").Int())
			assert.Equal(t, "gzip", sample.Get("content_encoding").String())
			assert.False(t, sample.Get("sample_bps").Exists())
			assert.Equal(t, int64(2), sample.Get("upstream_attempt_count").Int())
			attempts := sample.Get("upstream_attempts").Array()
			require.Len(t, attempts, 2)
			assert.Equal(t, int64(1), attempts[0].Get("channel_id").Int())
			assert.Equal(t, int64(http.StatusServiceUnavailable), attempts[0].Get("http_status").Int())
			assert.False(t, attempts[0].Get("first_sse_ms").Exists())
			assert.Equal(t, int64(2), attempts[1].Get("channel_id").Int())
			assert.Equal(t, int64(len(payload)), attempts[1].Get("request_body_bytes").Int())
			for _, field := range []string{"get_conn_ms", "got_conn_ms", "connection_reused", "headers_written_ms", "request_written_ms", "first_response_byte_ms", "response_headers_ms", "first_sse_ms"} {
				assert.True(t, attempts[1].Get(field).Exists(), field)
			}
			assert.True(t, sample.Get("body_complete_ms").Exists())
			assert.True(t, sample.Get("downstream_first_sse_flushed_ms").Exists())
			assert.Equal(t, tc.wantText, attempts[1].Get("first_text_ms").Exists())
			assert.Equal(t, tc.wantText, sample.Get("downstream_first_chat_text_flushed_ms").Exists())
		})
	}
}

func setupRelayRouterTestDB(t *testing.T) {
	t.Helper()

	gin.SetMode(gin.TestMode)
	originalIsMasterNode := common.IsMasterNode
	originalRedisEnabled := common.RedisEnabled
	originalSQLitePath := common.SQLitePath
	originalMainDatabaseType := common.MainDatabaseType()
	originalLogDatabaseType := common.LogDatabaseType()
	originalSQLDSN, hadSQLDSN := os.LookupEnv("SQL_DSN")

	common.IsMasterNode = false
	common.RedisEnabled = false
	common.SQLitePath = fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, os.Setenv("SQL_DSN", "local"))
	require.NoError(t, model.InitDB())
	model.LOG_DB = model.DB
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.Ability{}))

	t.Cleanup(func() {
		if sqlDB, err := model.DB.DB(); err == nil {
			_ = sqlDB.Close()
		}
		common.IsMasterNode = originalIsMasterNode
		common.RedisEnabled = originalRedisEnabled
		common.SQLitePath = originalSQLitePath
		common.SetDatabaseTypes(originalMainDatabaseType, originalLogDatabaseType)
		if hadSQLDSN {
			require.NoError(t, os.Setenv("SQL_DSN", originalSQLDSN))
		} else {
			require.NoError(t, os.Unsetenv("SQL_DSN"))
		}
	})
}
