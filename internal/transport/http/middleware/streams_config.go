package middleware

// StreamsConfig bounds the long-lived streams of the UI and API listener.
type StreamsConfig struct {
	// MaxPerIP caps the long-lived streams (events, logs) one client IP may hold
	// open. 0 or negative disables the cap.
	MaxPerIP int `yaml:"max_per_ip"`
}
