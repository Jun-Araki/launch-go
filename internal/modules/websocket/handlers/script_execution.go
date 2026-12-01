package handlers

import (
	"context"
	"strconv"
	"time"

	"github.com/gofiber/contrib/websocket"
	"github.com/gofiber/fiber/v2"

	scriptmodels "github.com/kkz6/launch-go/internal/modules/script/models"
	servermodels "github.com/kkz6/launch-go/internal/modules/server/models"
)

// ScriptExecutionHandler observes worker-owned executions. Connecting, closing,
// or reconnecting a monitor must never execute a remote command.
type ScriptExecutionHandler struct{ Base }

func NewScriptExecutionHandler(base Base) *ScriptExecutionHandler {
	return &ScriptExecutionHandler{Base: base.WithComponent("script-execution")}
}

func (h *ScriptExecutionHandler) Handler() fiber.Handler {
	return websocket.New(func(c *websocket.Conn) {
		defer c.Close()
		executionID, err := strconv.ParseUint(c.Query("executionId"), 10, 64)
		if err != nil || executionID == 0 {
			h.sendError(c, "Invalid executionId")
			return
		}
		claims, err := h.Authenticate(c)
		if err != nil {
			h.sendError(c, "Authentication failed")
			return
		}
		if err := h.Authorize(context.Background(), claims, "script.view"); err != nil {
			h.sendError(c, "Permission denied")
			return
		}
		execution, err := h.findVisibleExecution(executionID, claims.UserID, claims.TeamID)
		if err != nil {
			h.sendError(c, "Execution not found")
			return
		}
		// One reader notices disconnected observers even when the script is quiet.
		disconnected := make(chan struct{})
		go func() {
			defer close(disconnected)
			for {
				if _, _, err := c.ReadMessage(); err != nil {
					return
				}
			}
		}()
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		offset := 0
		var lastStatus scriptmodels.ExecutionStatus
		send := func(message map[string]any) bool {
			_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
			return h.SendJSON(c, message) == nil
		}
		for {
			if execution.Output != nil && len(*execution.Output) > offset {
				// Output is always enveloped: JSON printed by a shell is data, never a
				// protocol message (even if it contains type:"completed").
				if !send(map[string]any{"type": "output", "output": (*execution.Output)[offset:]}) {
					return
				}
				offset = len(*execution.Output)
			}
			if execution.IsComplete() {
				send(map[string]any{"type": "completed", "status": string(execution.Status), "exit_code": execution.ExitCode})
				return
			}
			if lastStatus != execution.Status {
				kind := "pending"
				if execution.Status == scriptmodels.ExecutionStatusRunning {
					kind = "started"
				}
				if !send(map[string]any{"type": kind, "status": string(execution.Status)}) {
					return
				}
				lastStatus = execution.Status
			}
			select {
			case <-disconnected:
				return
			case <-ticker.C:
				// Sharing and the server's team may change during a long-running
				// script. Recheck visibility before sending any newer output.
				execution, err = h.findVisibleExecution(executionID, claims.UserID, claims.TeamID)
				if err != nil {
					h.sendError(c, "Execution not found")
					return
				}
			}
		}
	})
}

func (h *ScriptExecutionHandler) findVisibleExecution(executionID uint64, userID, teamID string) (*scriptmodels.ScriptExecution, error) {
	var execution scriptmodels.ScriptExecution
	servers := h.DB.Model(&servermodels.Server{}).Select("id").Where("team_id = ?", teamID)
	scripts := h.DB.Model(&scriptmodels.Script{}).Select("id").Where(
		"(user_id = ? AND (team_id IS NULL OR team_id = '')) OR (team_id = ? AND team_id <> '')", userID, teamID,
	)
	err := h.DB.Where("server_id IN (?)", servers).
		Where("script_id IN (?)", scripts).
		First(&execution, executionID).Error
	return &execution, err
}

func (h *ScriptExecutionHandler) sendError(c *websocket.Conn, message string) {
	h.LogWarn(message)
	_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_ = h.SendJSON(c, map[string]any{"type": "error", "message": h.Translate(c, message)})
}
