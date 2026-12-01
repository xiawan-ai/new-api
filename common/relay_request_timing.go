package common

import (
	"context"
	"io"
	"net/http"
	"net/http/httptrace"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/ojson"
)

const maxRelayTimingAttempts = 8

type relayTimingKey struct{}
type relayUpstreamTimingKey struct{}

// RelayRequestTiming collects a bounded sample without retaining request or
// response content. All timestamps are elapsed milliseconds from gateway entry.
type RelayRequestTiming struct {
	started   time.Time
	wireBytes atomic.Int64
	mu        sync.Mutex
	sample    relayTimingSample
	upstream  []*RelayUpstreamTiming
}

type relayTimingSample struct {
	SampleBPS                 int                   `json:"sample_bps"`
	HTTPStatus                int                   `json:"http_status"`
	RequestElapsedMS          int64                 `json:"request_elapsed_ms"`
	ClientCanceled            bool                  `json:"client_canceled,omitempty"`
	ContentEncoding           string                `json:"content_encoding"`
	IngressWireBytes          int64                 `json:"ingress_wire_bytes"`
	IngressDecodedBytes       *int64                `json:"ingress_decoded_bytes,omitempty"`
	BodyReadStartMS           *int64                `json:"body_read_start_ms,omitempty"`
	BodyCompleteMS            *int64                `json:"body_complete_ms,omitempty"`
	BodyReadFailedMS          *int64                `json:"body_read_failed_ms,omitempty"`
	BodyStoredOnDisk          *bool                 `json:"body_stored_on_disk,omitempty"`
	RouteSelectedMS           *int64                `json:"route_selected_ms,omitempty"`
	RequestValidatedMS        *int64                `json:"request_validated_ms,omitempty"`
	BillingPreparedMS         *int64                `json:"billing_prepared_ms,omitempty"`
	StreamRequested           *bool                 `json:"stream_requested,omitempty"`
	ChannelAttempts           int                   `json:"channel_attempts"`
	UpstreamAttemptCount      int                   `json:"upstream_attempt_count"`
	UpstreamAttempts          []relayUpstreamSample `json:"upstream_attempts,omitempty"`
	DownstreamFirstSSEMS      *int64                `json:"downstream_first_sse_flushed_ms,omitempty"`
	DownstreamFirstChatTextMS *int64                `json:"downstream_first_chat_text_flushed_ms,omitempty"`
}

// RelayUpstreamTiming holds one HTTP attempt. Transport callbacks can run
// concurrently or finish after the HTTP call returns.
type RelayUpstreamTiming struct {
	started time.Time
	mu      sync.Mutex
	sample  relayUpstreamSample
}

type relayUpstreamSample struct {
	Attempt               int    `json:"attempt"`
	ChannelID             int    `json:"channel_id"`
	StartMS               int64  `json:"start_ms"`
	RequestBodyBytes      *int64 `json:"request_body_bytes,omitempty"`
	GetConnMS             *int64 `json:"get_conn_ms,omitempty"`
	GotConnMS             *int64 `json:"got_conn_ms,omitempty"`
	ConnectionReused      *bool  `json:"connection_reused,omitempty"`
	HeadersWrittenMS      *int64 `json:"headers_written_ms,omitempty"`
	RequestWrittenMS      *int64 `json:"request_written_ms,omitempty"`
	RequestWriteCallbacks int    `json:"request_write_callbacks"`
	RequestWriteErrors    int    `json:"request_write_errors"`
	FirstResponseByteMS   *int64 `json:"first_response_byte_ms,omitempty"`
	ResponseHeadersMS     *int64 `json:"response_headers_ms,omitempty"`
	HTTPStatus            int    `json:"http_status,omitempty"`
	HTTPMajorVersion      int    `json:"http_major_version,omitempty"`
	TransportFailedMS     *int64 `json:"transport_failed_ms,omitempty"`
	FirstSSEMS            *int64 `json:"first_sse_ms,omitempty"`
	FirstTextMS           *int64 `json:"first_text_ms,omitempty"`
}

// StartRelayRequestTiming wraps the inbound reader before request decompression.
// Wire bytes are HTTP body payload bytes read by the application, excluding
// HTTP framing/TLS overhead (and may be partial when reading is interrupted).
func StartRelayRequestTiming(req *http.Request, sampleBPS int) (*http.Request, *RelayRequestTiming) {
	encoding := req.Header.Get("Content-Encoding")
	switch encoding {
	case "", "identity":
		encoding = "identity"
	case "gzip", "br", "zstd":
	default:
		encoding = "other"
	}
	timing := &RelayRequestTiming{
		started: time.Now(),
		sample:  relayTimingSample{SampleBPS: sampleBPS, ContentEncoding: encoding},
	}
	req = req.WithContext(context.WithValue(req.Context(), relayTimingKey{}, timing))
	if req.Body != nil && req.Body != http.NoBody {
		req.Body = &relayCountingBody{ReadCloser: req.Body, bytes: &timing.wireBytes}
	}
	return req, timing
}

type relayCountingBody struct {
	io.ReadCloser
	bytes *atomic.Int64
}

func (body *relayCountingBody) Read(p []byte) (int, error) {
	n, err := body.ReadCloser.Read(p)
	body.bytes.Add(int64(n))
	return n, err
}

func GetRelayRequestTiming(req *http.Request) *RelayRequestTiming {
	if req == nil {
		return nil
	}
	timing, _ := req.Context().Value(relayTimingKey{}).(*RelayRequestTiming)
	return timing
}

func (t *RelayRequestTiming) markBodyReadStart() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sample.BodyReadStartMS = new(time.Since(t.started).Milliseconds())
}

func (t *RelayRequestTiming) markBodyReadResult(storage BodyStorage, err error) {
	elapsed := time.Since(t.started).Milliseconds()
	t.mu.Lock()
	defer t.mu.Unlock()
	if err != nil {
		t.sample.BodyReadFailedMS = &elapsed
		return
	}
	t.sample.BodyCompleteMS = &elapsed
	t.sample.IngressDecodedBytes = new(storage.Size())
	t.sample.BodyStoredOnDisk = new(storage.IsDisk())
}

func (t *RelayRequestTiming) MarkRouteSelected() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sample.RouteSelectedMS = new(time.Since(t.started).Milliseconds())
}

func (t *RelayRequestTiming) MarkRequestValidated(stream bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sample.RequestValidatedMS = new(time.Since(t.started).Milliseconds())
	t.sample.StreamRequested = &stream
}

func (t *RelayRequestTiming) MarkBillingPrepared() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sample.BillingPreparedMS = new(time.Since(t.started).Milliseconds())
}

// TraceUpstream attaches timing only; it preserves the outgoing request's
// existing context lifetime and httptrace callbacks.
func (t *RelayRequestTiming) TraceUpstream(req *http.Request, channelID int) (*http.Request, *RelayUpstreamTiming) {
	a := &RelayUpstreamTiming{
		started: t.started,
		sample:  relayUpstreamSample{ChannelID: channelID, StartMS: time.Since(t.started).Milliseconds()},
	}
	if req.ContentLength > 0 || req.Body == nil || req.Body == http.NoBody {
		a.sample.RequestBodyBytes = new(req.ContentLength)
	}

	t.mu.Lock()
	t.sample.UpstreamAttemptCount++
	a.sample.Attempt = t.sample.UpstreamAttemptCount
	if len(t.upstream) == maxRelayTimingAttempts {
		// Keep the first few attempts and the last, even with a large retry budget.
		t.upstream[len(t.upstream)-1] = a
	} else {
		t.upstream = append(t.upstream, a)
	}
	t.mu.Unlock()

	trace := &httptrace.ClientTrace{
		GetConn: func(string) {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.sample.GetConnMS = new(time.Since(a.started).Milliseconds())
			a.sample.GotConnMS = nil
			a.sample.ConnectionReused = nil
			a.sample.HeadersWrittenMS = nil
			a.sample.RequestWrittenMS = nil
		},
		GotConn: func(conn httptrace.GotConnInfo) {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.sample.GotConnMS = new(time.Since(a.started).Milliseconds())
			a.sample.ConnectionReused = new(conn.Reused)
		},
		WroteHeaders: func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.sample.HeadersWrittenMS = new(time.Since(a.started).Milliseconds())
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.sample.RequestWriteCallbacks++
			if info.Err != nil {
				a.sample.RequestWriteErrors++
				return
			}
			a.sample.RequestWrittenMS = new(time.Since(a.started).Milliseconds())
		},
		GotFirstResponseByte: func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.sample.FirstResponseByteMS == nil {
				a.sample.FirstResponseByteMS = new(time.Since(a.started).Milliseconds())
			}
		},
	}
	ctx := context.WithValue(req.Context(), relayUpstreamTimingKey{}, a)
	return req.WithContext(httptrace.WithClientTrace(ctx, trace)), a
}

func (a *RelayUpstreamTiming) RecordHTTPResult(resp *http.Response, err error) {
	elapsed := time.Since(a.started).Milliseconds()
	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil || resp == nil {
		a.sample.TransportFailedMS = &elapsed
		return
	}
	a.sample.ResponseHeadersMS = &elapsed
	a.sample.HTTPStatus = resp.StatusCode
	a.sample.HTTPMajorVersion = resp.ProtoMajor
}

func GetRelayUpstreamTiming(resp *http.Response) *RelayUpstreamTiming {
	if resp == nil || resp.Request == nil {
		return nil
	}
	a, _ := resp.Request.Context().Value(relayUpstreamTimingKey{}).(*RelayUpstreamTiming)
	return a
}

// ObserveSSE records the first non-empty data payload and first text delta.
// True means the scanner can stop inspecting subsequent payloads.
func (a *RelayUpstreamTiming) ObserveSSE(data string) bool {
	elapsed := time.Since(a.started).Milliseconds()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sample.FirstSSEMS == nil {
		a.sample.FirstSSEMS = &elapsed
	}
	if a.sample.FirstTextMS != nil {
		return true
	}
	if hasChatText(data) {
		a.sample.FirstTextMS = &elapsed
		return true
	}
	// A Chat route can use Responses or Messages upstream. Reasoning, tool
	// calls and role/usage-only chunks are not text deltas in any protocol.
	switch ojson.Get(data, "type").String() {
	case "response.output_text.delta":
		if ojson.Get(data, "delta").String() != "" {
			a.sample.FirstTextMS = &elapsed
		}
	case "content_block_delta":
		if ojson.Get(data, "delta.type").String() == "text_delta" && ojson.Get(data, "delta.text").String() != "" {
			a.sample.FirstTextMS = &elapsed
		}
	}
	return a.sample.FirstTextMS != nil
}

func (t *RelayRequestTiming) ObserveChatFlush(data string) {
	if data == "" || data == "[DONE]" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sample.DownstreamFirstChatTextMS != nil {
		return
	}
	elapsed := time.Since(t.started).Milliseconds()
	if t.sample.DownstreamFirstSSEMS == nil {
		t.sample.DownstreamFirstSSEMS = &elapsed
	}
	if hasChatText(data) {
		t.sample.DownstreamFirstChatTextMS = &elapsed
	}
}

func hasChatText(data string) bool {
	return slices.ContainsFunc(ojson.Get(data, "choices").Array(), func(choice ojson.Result) bool {
		text := choice.Get("delta.content")
		return text.Type == ojson.String && text.String() != ""
	})
}

func (t *RelayRequestTiming) Snapshot(status, channelAttempts int, clientCanceled bool) relayTimingSample {
	t.mu.Lock()
	defer t.mu.Unlock()
	result := t.sample
	result.HTTPStatus = status
	result.ChannelAttempts = channelAttempts
	result.ClientCanceled = clientCanceled
	result.RequestElapsedMS = time.Since(t.started).Milliseconds()
	result.IngressWireBytes = t.wireBytes.Load()
	for _, attempt := range t.upstream {
		attempt.mu.Lock()
		result.UpstreamAttempts = append(result.UpstreamAttempts, attempt.sample)
		attempt.mu.Unlock()
	}
	return result
}
