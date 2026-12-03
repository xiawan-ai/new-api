package middleware

import (
	"net/http"
	"os"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/gin-gonic/gin"
)

// RelayRequestTimings records every HTTP Chat Completions request when enabled,
// before decompression. A nil handler means diagnostics are disabled.
func RelayRequestTimings() gin.HandlerFunc {
	value := os.Getenv("RELAY_REQUEST_TIMING_ENABLED")
	if value == "" {
		return nil
	}
	enabled, err := strconv.ParseBool(value)
	if err != nil {
		common.SysError(common.LogText("RELAY_REQUEST_TIMING_ENABLED must be true or false; relay request timing is disabled"))
		return nil
	}
	if !enabled {
		return nil
	}
	return func(c *gin.Context) {
		if c.Request.Method != http.MethodPost || c.FullPath() != "/v1/chat/completions" {
			c.Next()
			return
		}
		req, timing := common.StartRelayRequestTiming(c.Request)
		c.Request = req
		c.Next()

		sample := timing.Snapshot(c.Writer.Status(), len(c.GetStringSlice("use_channel")), req.Context().Err() != nil)
		if sample.BodyReadStartMS == nil && sample.IngressWireBytes == 0 && sample.UpstreamAttemptCount == 0 {
			return // No observed body or relay activity (e.g. auth rejection).
		}
		if encoded, err := common.Marshal(sample); err == nil {
			logger.LogInfo(c, "relay_request_timing "+string(encoded))
		}
	}
}
