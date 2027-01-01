package parent

import "time"

// Hurry shortens every wait so tests do not sit through real backoffs.
func (l *Link) Hurry(rejectedRetry time.Duration) {
	l.timing = timing{
		minBackoff:     5 * time.Millisecond,
		maxBackoff:     20 * time.Millisecond,
		rejectedRetry:  rejectedRetry,
		replacedRetry:  rejectedRetry,
		credentialPoll: 5 * time.Millisecond,
		keepAlive:      time.Second,
		stable:         time.Hour,
	}
}

var PrivateAddress = privateAddress
