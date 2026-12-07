package mybrightday

// Config holds connection settings for the MyBrightDay API.
type Config struct {
	// Session is the MyBrightDay session cookie obtained by logging in
	// through the browser. The server accepts it for 14 days after it was
	// last signed and re-signs it on every response, so each run stores the
	// refreshed value and the window restarts; it only expires after 14 days
	// without a run.
	Session string `yaml:"session" desc:"MyBrightDay session cookie (obtained by logging in; see README)"`
	// BaseURL is the API base URL.
	BaseURL string `yaml:"base_url" desc:"MyBrightDay API base URL"`
}
