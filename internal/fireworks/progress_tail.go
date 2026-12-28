package fireworks

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
	"time"

	"goated/internal/agent"
	"goated/internal/msglog"
)

const (
	progressPollInterval = 120 * time.Millisecond
	// progressMaxLineBytes bounds a single NDJSON progress line so a runaway
	// runtime cannot make the daemon allocate without limit.
	progressMaxLineBytes = 256 * 1024
)

// tailProgressFile follows an NDJSON progress stream written by goated-fw and
// forwards every complete line to sink until stop is closed. One final pass runs
// after stop so trailing events (notably turn_end) are never dropped.
func tailProgressFile(
	path, chatID string,
	sink agent.ActivitySink,
	stop <-chan struct{},
	redactor *msglog.Redactor,
) {
	if strings.TrimSpace(path) == "" || sink == nil {
		return
	}

	var offset int64
	var pending []byte
	readOnce := func() bool {
		f, err := os.Open(path)
		if err != nil {
			return false
		}
		defer f.Close()
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return false
		}
		chunk, err := io.ReadAll(f)
		if err != nil || len(chunk) == 0 {
			return false
		}
		offset += int64(len(chunk))
		pending = append(pending, chunk...)
		for {
			idx := bytes.IndexByte(pending, '\n')
			if idx < 0 {
				break
			}
			line := bytes.TrimSpace(pending[:idx])
			pending = pending[idx+1:]
			forwardProgressLine(line, chatID, sink, redactor)
		}
		return true
	}

	for {
		readOnce()
		select {
		case <-stop:
			// Drain anything written between the last poll and process exit.
			for readOnce() {
			}
			if line := bytes.TrimSpace(pending); len(line) > 0 {
				forwardProgressLine(line, chatID, sink, redactor)
			}
			return
		case <-time.After(progressPollInterval):
		}
	}
}

func forwardProgressLine(line []byte, chatID string, sink agent.ActivitySink, redactor *msglog.Redactor) {
	if len(line) == 0 || len(line) > progressMaxLineBytes {
		return
	}
	text := string(line)
	if redactor != nil {
		text = redactor.Redact(text)
	}
	if !json.Valid([]byte(text)) {
		return
	}
	// Stamp chat_id when the runtime omitted it so the client can route the event.
	var probe struct {
		ChatID string `json:"chat_id"`
	}
	if json.Unmarshal([]byte(text), &probe) == nil && strings.TrimSpace(probe.ChatID) == "" && chatID != "" {
		var obj map[string]any
		if json.Unmarshal([]byte(text), &obj) == nil {
			obj["chat_id"] = chatID
			if rebuilt, err := json.Marshal(obj); err == nil {
				text = string(rebuilt)
			}
		}
	}
	sink(chatID, json.RawMessage(text))
}

// readProgressFile is a test helper that reads a whole progress file.
func readProgressFile(path string) []json.RawMessage {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []json.RawMessage
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 16*1024), progressMaxLineBytes)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) > 0 && json.Valid(line) {
			out = append(out, json.RawMessage(append([]byte(nil), line...)))
		}
	}
	return out
}
