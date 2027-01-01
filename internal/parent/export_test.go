package parent

import (
	"net/http"
	"time"
)

// Hurry shortens every wait so tests do not sit through real backoffs.
func (l *Link) Hurry(rejectedRetry time.Duration) {
	l.timing = timing{
		minBackoff:       5 * time.Millisecond,
		maxBackoff:       20 * time.Millisecond,
		rejectedRetry:    rejectedRetry,
		replacedRetry:    rejectedRetry,
		credentialPoll:   5 * time.Millisecond,
		keepAlive:        time.Second,
		stable:           time.Hour,
		writeTimeout:     10 * time.Second,
		bulkWriteTimeout: time.Minute,
	}
}

// WriteTimeout makes writes fail sooner and leaves keepalives out of it.
func (l *Link) WriteTimeout(timeout time.Duration) {
	l.timing.writeTimeout, l.timing.bulkWriteTimeout = timeout, timeout
	l.timing.keepAlive = time.Hour
}

var ConnectURL = connectURL

// UsesProxy reports whether a handshake with target could go through a proxy.
func UsesProxy(target string) bool {
	return dialClient(target).Transport.(*http.Transport).Proxy != nil
}

var PrivateAddress = privateAddress
