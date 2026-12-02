package model

import "time"

type Quality string

const (
	QualityConfirmed Quality = "confirmed"
	QualityDerived   Quality = "derived"
	QualityStale     Quality = "stale"
	QualityUnknown   Quality = "unknown"
)

type FieldState struct {
	Value                any       `json:"value"`
	Quality              Quality   `json:"quality"`
	Source               string    `json:"source"`
	ObservedAt           time.Time `json:"observed_at"`
	CommittedAt          time.Time `json:"committed_at"`
	FieldRevision        int64     `json:"field_revision"`
	ConnectionGeneration string    `json:"connection_generation"`
}

type Event struct {
	Seq        int64          `json:"seq"`
	EventID    string         `json:"event_id"`
	BootID     string         `json:"boot_id"`
	Type       string         `json:"type"`
	Instrument string         `json:"instrument,omitempty"`
	Source     string         `json:"source"`
	Payload    map[string]any `json:"payload,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
}

type LeaseMode string

const (
	LeaseObserve   LeaseMode = "observe"
	LeaseShared    LeaseMode = "shared"
	LeaseExclusive LeaseMode = "exclusive"
)

type Lease struct {
	ID           string    `json:"id"`
	Instrument   string    `json:"instrument"`
	Resource     string    `json:"resource"`
	Owner        string    `json:"owner"`
	Mode         LeaseMode `json:"mode"`
	Purpose      string    `json:"purpose,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	ExpiresAt    time.Time `json:"expires_at"`
	FencingToken string    `json:"fencing_token"`
	Generation   int64     `json:"generation"`
	// Epoch 是 (instrument, resource) 的租约世代号：同资源新租约会使旧 token 失效。
	Epoch    int64          `json:"epoch"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

type OperationResult struct {
	OK          bool           `json:"ok"`
	Instrument  string         `json:"instrument"`
	Operation   string         `json:"operation"`
	Source      string         `json:"source"`
	Result      map[string]any `json:"result,omitempty"`
	StateBefore map[string]any `json:"state_before,omitempty"`
	StateAfter  map[string]any `json:"state_after,omitempty"`
	Changes     []string       `json:"changes,omitempty"`
	Seq         int64          `json:"seq"`
	LatencyMS   int64          `json:"latency_ms"`
	ErrorType   string         `json:"error_type,omitempty"`
	Error       string         `json:"error,omitempty"`
	RequestID   string         `json:"request_id,omitempty"`
}
