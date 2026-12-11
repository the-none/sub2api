package admin

import (
	"context"
	"strconv"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

type claudeReservationAdmin interface {
	Get(context.Context, int64) (*service.ClaudeResetReservationView, error)
	GetBatch(context.Context, []int64) (map[int64]*service.ClaudeResetReservationView, error)
	Create(context.Context, int64, int) (*service.ClaudeResetReservationView, error)
	Cancel(context.Context, int64, string) (*service.ClaudeResetReservationView, error)
}

func (h *AccountHandler) SetClaudeResetReservationService(s *service.ClaudeResetReservationService) {
	h.claudeResetReservations = s
}
func (h *AccountHandler) claudeReservationAccountID(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		response.BadRequest(c, "Invalid account ID")
		return 0, false
	}
	if h.claudeResetReservations == nil {
		response.BadRequest(c, "reset reservations are not enabled")
		return 0, false
	}
	return id, true
}

func (h *AccountHandler) GetClaudeResetReservation(c *gin.Context) {
	id, ok := h.claudeReservationAccountID(c)
	if !ok {
		return
	}
	result, err := h.claudeResetReservations.Get(c.Request.Context(), id)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, result)
}

func (h *AccountHandler) GetBatchClaudeResetReservations(c *gin.Context) {
	if h.claudeResetReservations == nil {
		response.BadRequest(c, "reset reservations are not enabled")
		return
	}
	var input struct {
		AccountIDs []int64 `json:"account_ids" binding:"required,min=1,max=200,dive,gt=0"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		response.BadRequest(c, "Invalid account IDs")
		return
	}
	results, err := h.claudeResetReservations.GetBatch(c.Request.Context(), input.AccountIDs)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	out := make(map[string]any, len(results))
	for id, view := range results {
		out[strconv.FormatInt(id, 10)] = view
	}
	response.Success(c, out)
}

func (h *AccountHandler) CreateClaudeResetReservation(c *gin.Context) {
	id, ok := h.claudeReservationAccountID(c)
	if !ok {
		return
	}
	var input struct {
		LeadMinutes *int `json:"lead_minutes" binding:"omitempty,min=20,max=1440"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		response.BadRequest(c, "Invalid reservation")
		return
	}
	lead := 20
	if input.LeadMinutes != nil {
		lead = *input.LeadMinutes
	}
	result, err := h.claudeResetReservations.Create(c.Request.Context(), id, lead)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, result)
}

func (h *AccountHandler) CancelClaudeResetReservation(c *gin.Context) {
	id, ok := h.claudeReservationAccountID(c)
	if !ok {
		return
	}
	var input struct {
		ID string `json:"id" binding:"required,uuid"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		response.BadRequest(c, "A reservation ID is required")
		return
	}
	result, err := h.claudeResetReservations.Cancel(c.Request.Context(), id, input.ID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, result)
}
