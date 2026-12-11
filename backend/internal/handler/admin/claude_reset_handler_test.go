package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type claudeResetHandlerStub struct {
	key   string
	calls int
}

func (s *claudeResetHandlerStub) Query(context.Context, int64) (*service.ClaudeResetCredits, error) {
	return &service.ClaudeResetCredits{Credits: []service.ClaudeResetCredit{}}, nil
}

func (s *claudeResetHandlerStub) Redeem(_ context.Context, _ int64, key string) (*service.ClaudeResetOutcome, error) {
	s.calls++
	s.key = key
	if key == "" {
		return nil, service.ErrIdempotencyKeyRequired
	}
	return &service.ClaudeResetOutcome{Outcome: "reset", Cleared: []string{"five_hour"}}, nil
}

func TestClaudeResetHandlerRedeemContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stub := &claudeResetHandlerStub{}
	h := &AccountHandler{claudeResetCredits: stub}
	r := gin.New()
	r.POST("/accounts/:id/claude/reset-credits/redeem", h.RedeemClaudeResetCredit)

	req := httptest.NewRequest(http.MethodPost, "/accounts/1/claude/reset-credits/redeem", nil)
	req.Header.Set("Idempotency-Key", "same-operation")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "same-operation", stub.key)
	require.Contains(t, w.Body.String(), `"outcome":"reset"`)

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/accounts/1/claude/reset-credits/redeem", nil))
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "IDEMPOTENCY_KEY_REQUIRED")

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/accounts/abc/claude/reset-credits/redeem", nil))
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Equal(t, 2, stub.calls)
}

type claudeReservationHandlerStub struct {
	lead      int
	cancelled string
}

func (s *claudeReservationHandlerStub) Get(context.Context, int64) (*service.ClaudeResetReservationView, error) {
	return nil, nil
}
func (s *claudeReservationHandlerStub) GetBatch(_ context.Context, ids []int64) (map[int64]*service.ClaudeResetReservationView, error) {
	return map[int64]*service.ClaudeResetReservationView{ids[0]: nil}, nil
}
func (s *claudeReservationHandlerStub) Create(_ context.Context, _ int64, lead int) (*service.ClaudeResetReservationView, error) {
	s.lead = lead
	return &service.ClaudeResetReservationView{Status: "pending"}, nil
}
func (s *claudeReservationHandlerStub) Cancel(_ context.Context, _ int64, id string) (*service.ClaudeResetReservationView, error) {
	s.cancelled = id
	return &service.ClaudeResetReservationView{Status: "cancelled"}, nil
}
func TestClaudeResetReservationHandlerContracts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stub := &claudeReservationHandlerStub{}
	h := &AccountHandler{claudeResetReservations: stub}
	r := gin.New()
	r.POST("/batch", h.GetBatchClaudeResetReservations)
	r.GET("/:id/reservation", h.GetClaudeResetReservation)
	r.POST("/:id/reservation", h.CreateClaudeResetReservation)
	r.DELETE("/:id/reservation", h.CancelClaudeResetReservation)
	const id = "11f7eb82-b6af-4ce9-96d8-824404d0cc35"
	for _, tc := range []struct {
		method, path, body string
		status             int
		contains           string
	}{
		{"POST", "/batch", `{"account_ids":[2]}`, 200, `"2":null`},
		{"POST", "/batch", `{"account_ids":[0]}`, 400, "Invalid account IDs"},
		{"POST", "/batch", `{"account_ids":[]}`, 400, "Invalid account IDs"},
		{"GET", "/1/reservation", "", 200, "null"},
		{"GET", "/0/reservation", "", 400, "Invalid account ID"},
		{"POST", "/1/reservation", `{"lead_minutes":0}`, 400, "Invalid reservation"},
		{"POST", "/1/reservation", `{}`, 200, "pending"},
		{"DELETE", "/1/reservation", `{"id":"bad"}`, 400, "reservation ID"},
		{"DELETE", "/1/reservation", `{"id":"` + id + `"}`, 200, "cancelled"},
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		r.ServeHTTP(w, req)
		require.Equal(t, tc.status, w.Code)
		require.Contains(t, w.Body.String(), tc.contains)
	}
	require.Equal(t, 20, stub.lead)
	require.Equal(t, id, stub.cancelled)
}
