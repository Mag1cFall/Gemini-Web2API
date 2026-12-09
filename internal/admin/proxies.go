package admin

import (
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// checkProxies 检测全部代理池或单个指定代理（请求体含 id 或 url 时单条测活并返回出口 IP）
func (h *handler) checkProxies(c *gin.Context) {
	var input struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if c.Request.Body != nil {
		if err := json.NewDecoder(io.LimitReader(c.Request.Body, 4096)).Decode(&input); err != nil && !errors.Is(err, io.EOF) {
			writeError(c, http.StatusBadRequest, "invalid_request", "请求体不是有效的 JSON: "+err.Error())
			return
		}
	}
	target := cmp.Or(strings.TrimSpace(input.ID), strings.TrimSpace(input.URL))
	if target == "" {
		c.JSON(http.StatusOK, gin.H{"proxies": h.Accounts.CheckProxies(c.Request.Context())})
		return
	}
	status, proxies, ok := h.Accounts.CheckProxy(c.Request.Context(), target)
	if !ok {
		writeError(c, http.StatusNotFound, "proxy_not_found", "代理不在代理池中")
		return
	}
	c.JSON(http.StatusOK, gin.H{"proxy": status, "proxies": proxies})
}
