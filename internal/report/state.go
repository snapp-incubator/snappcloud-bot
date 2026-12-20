package report

import (
	"crypto/rand"
	"errors"
	"fmt"
)

// Status is where a report is in its life: built, waiting for a cloud admin,
// then sent, rejected or expired.
type Status string

const (
	StatusPending  Status = "pending"
	StatusSending  Status = "sending"
	StatusSent     Status = "sent"
	StatusRejected Status = "rejected"
	StatusExpired  Status = "expired"
)

// Delivery is what happened when an approved report was sent.
type Delivery struct {
	// Sent and SendFailed name emails by their mailing's name.
	Sent       []string `json:"sent,omitempty"`
	SendFailed []string `json:"sendFailed,omitempty"`
	// Unrouted names the emails nobody was configured to receive.
	Unrouted []string `json:"unrouted,omitempty"`
	// Rejected are the addresses that were skipped: the mail server refused
	// them, or they are not addresses.
	Rejected    []string `json:"rejected,omitempty"`
	Interrupted bool     `json:"interrupted,omitempty"`
}

// ErrNotFound means no report has that id.
var ErrNotFound = errors.New("no report with that id")

// idAlphabet leaves out the characters people misread when they type an id
// back, as schedule ids do.
const idAlphabet = "abcdefghjkmnpqrstwxyz23456789"

// NewReportID generates a short random report ID not present in taken.
func NewReportID(length int, taken func(string) bool) (string, error) {
	buf := make([]byte, length)
	for attempt := 0; attempt < 8; attempt++ {
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("generate report id: %w", err)
		}
		id := make([]byte, len(buf))
		for i, b := range buf {
			id[i] = idAlphabet[int(b)%len(idAlphabet)]
		}
		if !taken(string(id)) {
			return string(id), nil
		}
	}
	return "", errors.New("could not generate a unique report id")
}
