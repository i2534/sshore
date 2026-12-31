package event

// Event is the shared subsystem log/status event emitted to the frontend.
type Event struct {
	SourceType string `json:"source_type"`
	SourceID   string `json:"source_id"`
	TS         string `json:"ts"`
	Level      string `json:"level"`
	Message    string `json:"message"`
}

// EmitFunc delivers a subsystem Event.
type EmitFunc func(Event)
