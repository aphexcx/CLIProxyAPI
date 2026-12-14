package management

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

// GetClientKeyUsage returns each client key's month-to-date use of each
// credential group and model, with the key's caps, the share of each cap used
// and the 80 percent warn mark. Keys appear by label and a short hash, never
// in clear.
func (h *Handler) GetClientKeyUsage(c *gin.Context) {
	if h == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "handler not initialized"})
		return
	}
	h.mu.Lock()
	manager := h.authManager
	h.mu.Unlock()
	if manager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}
	c.JSON(http.StatusOK, manager.ClientKeyUsageReport(time.Now()))
}
