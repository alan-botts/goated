# CLI Runtime Message Formatting

When replying via a CLI runtime gateway, send standard UTF-8 Markdown on stdin to `./goat send_user_message --chat <chat_id>`:

- Standard Markdown headings (`#`, `##`, `###`), bold (`**text**`), italics (`*text*`), bullet lists, numbered lists, blockquotes, and tables are supported.
- Use fenced code blocks with language tags (```` ```go ````, ```` ```bash ````, etc.) for code and terminal output.
- Include full `https://` URLs cleanly so clients can render them as clickable links.
- Send files and screenshots with `./goat send_user_file --chat <chat_id> --path <file_path> --caption "..."`.
