package management

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func (h *Handler) GetWeightRobinQueue(c *gin.Context) {
	manager := h.authManager
	if manager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth manager not available"})
		return
	}

	selector := manager.GetSelector()
	if selector == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "selector not available"})
		return
	}

	model := c.Query("model")
	provider := c.Query("provider")
	allAuths := manager.List()

	if weightedSelector, ok := auth.UnwrapWeightedRobin(selector); ok {
		c.JSON(http.StatusOK, weightedSelector.QueueState(provider, model, allAuths))
		return
	}
	if smoothSelector := auth.UnwrapWeightedRoundRobinSelector(selector); smoothSelector != nil {
		c.JSON(http.StatusOK, smoothSelector.QueueState(provider, model, allAuths))
		return
	}
	c.JSON(http.StatusBadRequest, gin.H{"error": "current selector is not weight-robin or weighted-round-robin"})
}
