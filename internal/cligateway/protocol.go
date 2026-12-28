package cligateway

// ProtocolVersion is the Goated CLI runtime interface version supported by this connector.
const ProtocolVersion = 1

// Capabilities declares which optional subcommands and features a CLI runtime implements.
type Capabilities struct {
	Threads     bool `json:"threads,omitempty"`
	Media       bool `json:"media,omitempty"`
	Blocks      bool `json:"blocks,omitempty"`
	Reactions   bool `json:"reactions,omitempty"`
	Typing      bool `json:"typing,omitempty"`
	Activity    bool `json:"activity,omitempty"`
	Attachments bool `json:"attachments,omitempty"`
}

// InfoResponse is the JSON object printed to stdout by `<cli> info`.
type InfoResponse struct {
	ProtocolVersion int          `json:"protocol_version"`
	Name            string       `json:"name"`
	Version         string       `json:"version,omitempty"`
	Capabilities    Capabilities `json:"capabilities"`
	Formatting      string       `json:"formatting,omitempty"`
}

// ReceiveAttachment describes one inbound attachment included in a receive event.
type ReceiveAttachment struct {
	Index      int    `json:"index,omitempty"`
	FileID     string `json:"file_id,omitempty"`
	Filename   string `json:"filename,omitempty"`
	Path       string `json:"path,omitempty"`
	Outcome    string `json:"outcome,omitempty"`
	ReasonCode string `json:"reason_code,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Bytes      int64  `json:"bytes,omitempty"`
	MIMEType   string `json:"mime_type,omitempty"`
}

// ReceiveEvent is one NDJSON line emitted by `<cli> receive`.
type ReceiveEvent struct {
	Type              string              `json:"type"`
	ChatID            string              `json:"chat_id,omitempty"`
	MessageID         string              `json:"message_id,omitempty"`
	ThreadID          string              `json:"thread_id,omitempty"`
	UserID            string              `json:"user_id,omitempty"`
	UserName          string              `json:"user_name,omitempty"`
	UserUsername      string              `json:"user_username,omitempty"`
	ChatType          string              `json:"chat_type,omitempty"`
	Text              string              `json:"text,omitempty"`
	ReplyToText       string              `json:"reply_to_text,omitempty"`
	ReplyToUserName   string              `json:"reply_to_user_name,omitempty"`
	Reaction          string              `json:"reaction,omitempty"`
	ReactionMessageID string              `json:"reaction_message_id,omitempty"`
	Attachments       []ReceiveAttachment `json:"attachments,omitempty"`
	Messages          []ReceiveEvent      `json:"messages,omitempty"`
}

// SendResponse is the JSON object printed to stdout by send-message, send-file, and status.
type SendResponse struct {
	OK        bool   `json:"ok"`
	MessageID string `json:"message_id,omitempty"`
	Error     string `json:"error,omitempty"`
}
