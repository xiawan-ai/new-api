package middleware

import (
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/gin-gonic/gin"
)

// RelayRequestTimings reads the startup sample rate and samples only HTTP Chat
// Completions, before decompression. A nil handler means sampling is disabled.
func RelayRequestTimings() gin.HandlerFunc {
	value := os.Getenv("RELAY_REQUEST_TIMING_SAMPLE_BPS")
	if value == "" {
		return nil
	}
	sampleBPS, err := strconv.Atoi(value)
	if err != nil || sampleBPS < 0 || sampleBPS > 10000 {
		common.SysError(common.LogText("RELAY_REQUEST_TIMING_SAMPLE_BPS must be between 0 and 10000; relay request timing is disabled"))
		return nil
	}
	if sampleBPS == 0 {
		return nil
	}
	return func(c *gin.Context) {
		if c.Request.Method != http.MethodPost || c.FullPath() != "/v1/chat/completions" ||
			(sampleBPS < 10000 && rand.IntN(10000) >= sampleBPS) {
			c.Next()
			return
		}
		req, timing := common.StartRelayRequestTiming(c.Request, sampleBPS)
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
