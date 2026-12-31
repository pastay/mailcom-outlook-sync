package mailcom

import (
	"net/url"
	"strings"
)

type SSEEvent struct {
	ID    string
	Event string
	Data  string
}

type SubmissionResult struct {
	MessageID   string
	RawLocation string
}

// ParseSSE 解析标准 text/event-stream，兼容 CRLF、注释行与多行 data 字段。
func ParseSSE(text string) []SSEEvent {
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	chunks := strings.Split(normalized, "\n\n")
	events := make([]SSEEvent, 0, len(chunks))

	for _, chunk := range chunks {
		lines := strings.Split(chunk, "\n")
		var id, event string
		var dataLines []string

		for _, line := range lines {
			if line == "" || strings.HasPrefix(line, ":") {
				continue
			}
			field, rawVal := line, ""
			if idx := strings.IndexByte(line, ':'); idx != -1 {
				field = line[:idx]
				rawVal = line[idx+1:]
				if strings.HasPrefix(rawVal, " ") {
					rawVal = rawVal[1:]
				}
			}
			switch field {
			case "id":
				id = rawVal
			case "event":
				event = rawVal
			case "data":
				dataLines = append(dataLines, rawVal)
			}
		}

		if id != "" || event != "" || len(dataLines) > 0 {
			events = append(events, SSEEvent{
				ID:    id,
				Event: event,
				Data:  strings.Join(dataLines, "\n"),
			})
		}
	}
	return events
}

func ParseMailSubmissionResult(text string) (SubmissionResult, error) {
	events := ParseSSE(text)

	for _, ev := range events {
		if ev.Event == "error" && ev.Data != "" {
			return SubmissionResult{}, &MailComError{
				Message: "mail.com submission failed: " + strings.TrimSpace(ev.Data),
			}
		}
	}

	for _, ev := range events {
		if ev.Event == "success" && ev.Data != "" {
			rawLoc := strings.TrimSpace(ev.Data)
			parts := strings.Split(rawLoc, "/")
			encodedID := rawLoc
			for i := len(parts) - 1; i >= 0; i-- {
				if parts[i] != "" {
					encodedID = parts[i]
					break
				}
			}
			msgID, err := url.PathUnescape(encodedID)
			if err != nil {
				msgID = encodedID
			}
			return SubmissionResult{
				MessageID:   msgID,
				RawLocation: rawLoc,
			}, nil
		}
	}

	return SubmissionResult{}, &MailComError{
		Message: "mail.com submission did not return a success event",
	}
}
