package sprites

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// maxEventLine bounds one line of an NDJSON stream. Log lines can be long.
const maxEventLine = 1 << 20

// apiEvent is one line of an NDJSON stream from the Sprites API. Raw holds
// the whole line, for fields particular to a stream and for --json.
type apiEvent struct {
	Type  string          `json:"type"`
	Error json.RawMessage `json:"error"`
	Raw   json.RawMessage `json:"-"`
}

// decode reads the event's line into v.
func (e *apiEvent) decode(v any) error {
	return json.Unmarshal(e.Raw, v)
}

// err returns what an "error" event reports. The API sends a code and a
// message under "error", or, from some endpoints, a plain string.
func (e *apiEvent) err() error {
	var body struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}

	var text string

	switch {
	case json.Unmarshal(e.Error, &body) == nil && body.Message != "" && body.Code != "":
		return fmt.Errorf("%s (%s)", body.Message, body.Code)
	case body.Message != "":
		return errors.New(body.Message)
	case body.Code != "":
		return errors.New(body.Code)
	case json.Unmarshal(e.Error, &text) == nil && text != "":
		return errors.New(text)
	default:
		return fmt.Errorf("the Sprites API reported an error: %s", e.Raw)
	}
}

// readEvents calls fn with each event of an NDJSON stream until the stream
// ends or fn returns an error. Blank lines are skipped.
func readEvents(r io.Reader, fn func(*apiEvent) error) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), maxEventLine)

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}

		ev := &apiEvent{Raw: append(json.RawMessage(nil), line...)}
		if err := json.Unmarshal(line, ev); err != nil {
			return fmt.Errorf("the Sprites API sent an unreadable line: %w", err)
		}

		if err := fn(ev); err != nil {
			return err
		}
	}

	return scanner.Err()
}
