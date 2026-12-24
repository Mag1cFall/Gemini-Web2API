package admin

import (
	"errors"
	"net/http"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/localmcp"
	"github.com/gin-gonic/gin"
)

// LocalMCPService 是管理端查询本机工具运行状态与处理待批准调用的接口
type LocalMCPService interface {
	Status() LocalMCPStatus
	Resolve(id string, allow bool) error
}

// LocalMCPStatus 是管理端展示的本机工具状态、公网入口、账号登记情况、待批准项与最近调用
type LocalMCPStatus struct {
	Enabled         bool                    `json:"enabled"`
	Dir             string                  `json:"dir"`
	Mode            string                  `json:"mode"`
	AllowCommand    bool                    `json:"allow_command"`
	PublicURL       string                  `json:"public_url,omitempty"`
	LocalTarget     string                  `json:"local_target,omitempty"`
	TunnelMode      string                  `json:"tunnel_mode,omitempty"`
	TunnelURL       string                  `json:"tunnel_url,omitempty"`
	TunnelError     string                  `json:"tunnel_error,omitempty"`
	TunnelExpiresAt *time.Time              `json:"tunnel_expires_at,omitempty"`
	AppName         string                  `json:"app_name"`
	Models          []string                `json:"models"`
	Tools           []localmcp.Tool         `json:"tools"`
	Accounts        []LocalMCPAccountStatus `json:"accounts"`
	Pending         []localmcp.Approval     `json:"pending"`
	Calls           []localmcp.Call         `json:"calls"`
}

// LocalMCPAccountStatus 是单个账号在 Gemini 官网登记自定义应用的结果
type LocalMCPAccountStatus struct {
	AccountID     string     `json:"account_id"`
	Eligible      bool       `json:"eligible"`
	Registered    bool       `json:"registered"`
	PermissionsOK bool       `json:"permissions_ok"`
	AppID         string     `json:"app_id,omitempty"`
	Reason        string     `json:"reason,omitempty"`
	UpdatedAt     *time.Time `json:"updated_at,omitempty"`
}

func (h *handler) localMCPStatus(c *gin.Context) {
	if h.LocalMCP == nil {
		c.JSON(http.StatusOK, LocalMCPStatus{
			Mode:     localmcp.ModeConfirm,
			Models:   []string{},
			Tools:    []localmcp.Tool{},
			Accounts: []LocalMCPAccountStatus{},
			Pending:  []localmcp.Approval{},
			Calls:    []localmcp.Call{},
		})
		return
	}
	c.JSON(http.StatusOK, h.LocalMCP.Status())
}

func (h *handler) resolveLocalMCPApproval(c *gin.Context) {
	if h.LocalMCP == nil {
		writeError(c, http.StatusNotFound, "not_found", "本机工具未启用")
		return
	}
	var body struct {
		Allow bool `json:"allow"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		writeError(c, http.StatusBadRequest, "invalid_request", "请求体必须是包含 allow 布尔字段的 JSON")
		return
	}
	if err := h.LocalMCP.Resolve(c.Param("id"), body.Allow); err != nil {
		if errors.Is(err, localmcp.ErrApprovalNotFound) {
			writeError(c, http.StatusNotFound, "approval_not_found", "该待批准调用不存在或已超时结束")
			return
		}
		writeError(c, http.StatusInternalServerError, "approval_failed", err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
