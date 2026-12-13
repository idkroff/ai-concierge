package entity

import "time"

type TaskType string

const (
	NewBooking TaskType = "new_booking"
	Repeat     TaskType = "repeat"
	Reschedule TaskType = "reschedule"
	Cancel     TaskType = "cancel"
	Other      TaskType = "other"
)

type BookingDraft struct {
	Restaurant, RestaurantNorm, Phone, VenueType, Address string
	StartsAt                                              time.Time
	Guests                                                uint32
	Preferences                                           []string
	Context                                               string
}
type Booking struct {
	UserID int64
	ID     string
	BookingDraft
	UserName, Status, LastCallID    string
	CreatedAt, UpdatedAt, StartedAt time.Time
}
type HistoryAction string
type BookingChange struct {
	UserID                         int64
	BookingID, ID                  string
	Action                         HistoryAction
	OldParams, NewParams           BookingDraft
	CallID, Outcome, OutcomeReason string
	CreatedAt, StartedAt           time.Time
}

type PrefCategory string

const (
	Hall  PrefCategory = "hall"
	Table PrefCategory = "table"
	Time  PrefCategory = "time"
	Menu  PrefCategory = "menu"
)

type Preference struct {
	UserID                             int64
	ID, FactKey                        string
	Version                            uint32
	Category                           PrefCategory
	Value, ValueNormalized, NormKey    string
	Embedding                          []float32
	SourceType, SourceRef, SourceQuote string
	IsActive                           bool
	ReplacedBy                         string
	CreatedAt, StartedAt               time.Time
}
type TranscriptEntry struct {
	Role string `json:"role"`
	Text string `json:"text"`
}
type CallTranscript struct {
	UserID                    int64
	CallID, BookingID, TaskID string
	TaskType                  TaskType
	Transcript                []TranscriptEntry
	EndReason, Summary        string
	CreatedAt, StartedAt      time.Time
}
type Event struct {
	UserID                      int64
	ID, Type, TaskID, BookingID string
	TaskType                    TaskType
	TS, StartedAt               time.Time
	Attrs                       map[string]any
}
