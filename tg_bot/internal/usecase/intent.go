package usecase

import (
	"context"
	"time"

	"tg_bot/internal/domain/entity"
)

type Intent struct {
	RequestNote    string          `json:"request_note"`
	Type           entity.TaskType `json:"intent"`
	RestaurantName string          `json:"restaurant_name"`
	VenueType      string          `json:"venue_type"`
	SearchDate     string          `json:"search_date"`
	SearchTime     string          `json:"search_time"`
	NewDate        string          `json:"new_date"`
	NewTime        string          `json:"new_time"`
	ShiftMinutes   int             `json:"shift_minutes"`
	Guests         uint32          `json:"guests"`
	RepeatMarker   bool            `json:"repeat_marker"`
}

type SearchFeatures struct{ RestaurantName, VenueType, Date, Time string }

func (i Intent) Features() SearchFeatures {
	return SearchFeatures{i.RestaurantName, i.VenueType, i.SearchDate, i.SearchTime}
}

type UserMessage struct {
	MessageID int    `json:"message_id"`
	Text      string `json:"text"`
}

type ExtractedFact struct {
	SourceMessageID int                 `json:"source_message_id"`
	Category        entity.PrefCategory `json:"category"`
	Value           string              `json:"value"`
	ValueNormalized string              `json:"value_normalized"`
	Permanence      string              `json:"permanence"`
	Subject         string              `json:"subject"`
	Health          bool                `json:"health"`
	Evidence        string              `json:"evidence"`
}

type Outcome struct {
	Summary    string `json:"summary"`
	StaffSpoke bool   `json:"staff_spoke"`
	Agreed     bool   `json:"agreed"`
	Refused    bool   `json:"refused"`
	Reason     string `json:"reason"`
}

type IntentParser interface {
	Parse(ctx context.Context, text string, now time.Time) (*Intent, error)
}

type Extractor interface {
	Extract(ctx context.Context, msgs []UserMessage, active []entity.Preference) ([]ExtractedFact, error)
}

type Embedder interface {
	Embed(ctx context.Context, text string) ([]float32, error)
}

type OutcomeJudge interface {
	Judge(ctx context.Context, t entity.TaskType, tr []TranscriptEntry) (Outcome, error)
}

type ExpectedJudge interface {
	JudgeExpected(ctx context.Context, task entity.TaskType, tr []TranscriptEntry, before, after entity.BookingDraft) (Outcome, error)
}
type ManualValidator interface {
	ValidateManual(ctx context.Context, category entity.PrefCategory, value string) (bool, error)
}

type Model interface {
	IntentParser
	Extractor
	Embedder
	OutcomeJudge
}
