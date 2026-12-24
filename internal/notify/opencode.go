package notify

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
)

type sessionStatusEvent struct {
	SessionID string
	Status    string
}

type questionEvent struct {
	ID        string
	SessionID string
	Questions []questionInfo
	CallID    string
}

type questionInfo struct {
	Question string
	Header   string
	Options  []Choice
	Custom   *bool
}

type permissionEvent struct {
	ID             string
	SessionID      string
	Title          string
	PermissionType string
	Patterns       []string
	AlwaysPatterns []string
	CallID         string
}

type sessionInfo struct {
	ID              string
	ParentSessionID string
	Title           string
	ProjectID       string
	Directory       string
}

func readSSE(body io.Reader, emit func(string)) error {
	reader := bufio.NewReader(body)
	var data strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			line = strings.TrimRight(line, "\r\n")
			switch {
			case strings.HasPrefix(line, "data:"):
				data.WriteString(strings.TrimSpace(line[5:]))
			case line == "" && data.Len() > 0:
				emit(data.String())
				data.Reset()
			}
		}
		if err != nil {
			if err == io.EOF {
				if data.Len() > 0 {
					emit(data.String())
				}
				return nil
			}
			return err
		}
	}
}

func payloadType(payload json.RawMessage) string {
	var envelope struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(payload, &envelope) != nil {
		return ""
	}
	return envelope.Type
}

func parseSessionStatus(payload json.RawMessage) (sessionStatusEvent, bool) {
	var event struct {
		Properties struct {
			SessionID string `json:"sessionID"`
			Status    struct {
				Type string `json:"type"`
			} `json:"status"`
		} `json:"properties"`
	}
	if json.Unmarshal(payload, &event) != nil || event.Properties.SessionID == "" || event.Properties.Status.Type == "" {
		return sessionStatusEvent{}, false
	}
	return sessionStatusEvent{SessionID: event.Properties.SessionID, Status: event.Properties.Status.Type}, true
}

func parseQuestionAsked(payload json.RawMessage) (questionEvent, bool) {
	var event struct {
		Properties struct {
			ID        string `json:"id"`
			SessionID string `json:"sessionID"`
			Tool      struct {
				CallID string `json:"callID"`
			} `json:"tool"`
			Questions []struct {
				Question string `json:"question"`
				Header   string `json:"header"`
				Options  []struct {
					Label       string `json:"label"`
					Description string `json:"description"`
				} `json:"options"`
				Custom *bool `json:"custom"`
			} `json:"questions"`
		} `json:"properties"`
	}
	if json.Unmarshal(payload, &event) != nil || event.Properties.ID == "" || event.Properties.SessionID == "" {
		return questionEvent{}, false
	}
	questions := make([]questionInfo, 0, len(event.Properties.Questions))
	for _, item := range event.Properties.Questions {
		options := make([]Choice, 0, len(item.Options))
		for _, option := range item.Options {
			options = append(options, Choice{Label: option.Label, Description: option.Description})
		}
		questions = append(questions, questionInfo{Question: item.Question, Header: item.Header, Options: options, Custom: item.Custom})
	}
	return questionEvent{
		ID:        event.Properties.ID,
		SessionID: event.Properties.SessionID,
		Questions: questions,
		CallID:    event.Properties.Tool.CallID,
	}, true
}

func parsePermissionAsked(payload json.RawMessage) (permissionEvent, bool) {
	var event struct {
		Properties struct {
			ID         string   `json:"id"`
			SessionID  string   `json:"sessionID"`
			Permission string   `json:"permission"`
			Patterns   []string `json:"patterns"`
			Always     []string `json:"always"`
			Tool       struct {
				CallID string `json:"callID"`
			} `json:"tool"`
		} `json:"properties"`
	}
	if json.Unmarshal(payload, &event) != nil || event.Properties.ID == "" || event.Properties.SessionID == "" {
		return permissionEvent{}, false
	}
	title := event.Properties.Permission
	if len(event.Properties.Patterns) > 0 {
		title = event.Properties.Permission + ": " + strings.Join(event.Properties.Patterns, ", ")
	}
	return permissionEvent{
		ID:             event.Properties.ID,
		SessionID:      event.Properties.SessionID,
		Title:          title,
		PermissionType: event.Properties.Permission,
		Patterns:       event.Properties.Patterns,
		AlwaysPatterns: event.Properties.Always,
		CallID:         event.Properties.Tool.CallID,
	}, true
}
