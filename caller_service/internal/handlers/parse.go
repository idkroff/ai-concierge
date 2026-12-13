package handlers

import (
	"concierge/internal/budget"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"concierge/internal/models"
	"concierge/internal/parser"
)

// ParseHandler — preview /parse: разбор сообщения и резолв номера без старта звонка.
type ParseHandler struct {
	parser *parser.Parser
	guard  *budget.Guard
}

func NewParseHandler(p *parser.Parser, g *budget.Guard) *ParseHandler {
	return &ParseHandler{parser: p, guard: g}
}

type parseRequest struct {
	Text string `json:"text"`
}

type parseResponse struct {
	Address      string `json:"address"`
	PhoneNumber  string `json:"phone_number"`
	Organization string `json:"organization"`
	Context      string `json:"context"`
	DisplayName  string `json:"display_name"`
	IsHotline    bool   `json:"is_hotline"`
}

func (h *ParseHandler) HandleParse(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		h.sendError(w, "Метод не поддерживается", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 16384)
	var req parseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Text) == "" || len(req.Text) > 8192 {
		h.sendError(w, "Параметр text обязателен", http.StatusBadRequest)
		return
	}

	// Резолв организации может включать веб-поиск + LLM, поэтому таймаут больше парсинга.
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	if h.guard.Parse() != nil {
		h.sendError(w, "Лимит разборов исчерпан", 429)
		return
	}
	parsed, err := h.parser.Parse(ctx, req.Text)
	if err != nil {
		if errors.Is(err, budget.ErrDenied) {
			h.sendError(w, "Лимит поиска исчерпан", 429)
			return
		}
		h.sendError(w, "Не удалось определить номер или поручение", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(parseResponse{
		Address:      parsed.Address,
		PhoneNumber:  parsed.PhoneNumber,
		Organization: parsed.Organization,
		Context:      parsed.Context,
		DisplayName:  parsed.DisplayName,
		IsHotline:    parsed.IsHotline,
	})
}

func (h *ParseHandler) sendError(w http.ResponseWriter, message string, statusCode int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	json.NewEncoder(w).Encode(models.ErrorResponse{Error: message})
}
