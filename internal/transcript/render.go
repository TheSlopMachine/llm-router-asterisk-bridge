package transcript

import (
	"errors"
	"fmt"
	"strings"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
)

// ErrUnsupported marks input that the harness cannot take.
var ErrUnsupported = errors.New("unsupported input")

const historyIntro = "This conversation started before this session. " +
	"Its earlier messages are below. Treat them as the real history and continue from its end.\n\n"

// TailParts turns the user and system messages that follow the last reply
// into the content of one user turn. Requirements, when set, end the turn
// as a separate text part.
func TailParts(messages []openai.Message, requirements string) ([]openai.ContentPart, error) {
	var parts []openai.ContentPart
	for _, message := range messages {
		switch message.Role {
		case "user":
			content, err := message.Parts()
			if err != nil {
				return nil, err
			}
			for _, part := range content {
				if part.Type == "text" && part.Text == "" {
					continue
				}
				parts = append(parts, part)
			}
		case "system", "developer":
			text, err := message.Text()
			if err != nil {
				return nil, err
			}
			parts = append(parts, textPart("<application_note>\n"+text+"\n</application_note>"))
		default:
			return nil, fmt.Errorf("%w: %s message after the last reply", ErrUnsupported, message.Role)
		}
	}
	return withRequirements(parts, requirements), nil
}

// FreshParts builds the first user turn of a new session for a conversation
// whose earlier part has no session: the history becomes text, the tail
// stays real content. When mapTool is non-nil, tool call names in the
// rendered history are translated through it.
func FreshParts(history, tail []openai.Message, requirements string, mapTool func(string) string) ([]openai.ContentPart, error) {
	if len(tail) > 0 && tail[0].Role == "tool" {
		// Tool results answer calls inside the history, so they join it.
		history = append(append([]openai.Message{}, history...), tail...)
		tail = nil
	}
	text, err := History(history, mapTool)
	if err != nil {
		return nil, err
	}
	parts := []openai.ContentPart{textPart(historyIntro + text)}
	if len(tail) == 0 {
		parts = append(parts, textPart("Continue the conversation from the end of the history."))
		return withRequirements(parts, requirements), nil
	}
	rest, err := TailParts(tail, requirements)
	if err != nil {
		return nil, err
	}
	return append(parts, rest...), nil
}

// RequirementsPart wraps reply requirements as the text part that ends a
// turn or a tool result.
func RequirementsPart(requirements string) openai.ContentPart {
	return textPart("<reply_requirements>\n" + requirements + "\n</reply_requirements>")
}

// History renders messages as a text transcript. Images and files become
// placeholders. When mapTool is non-nil, tool call names are translated
// through it.
func History(messages []openai.Message, mapTool func(string) string) (string, error) {
	var builder strings.Builder
	builder.WriteString("<conversation_history>\n")
	for _, message := range messages {
		parts, err := message.Parts()
		if err != nil {
			return "", err
		}
		switch message.Role {
		case "assistant":
			builder.WriteString("<message role=\"assistant\">\n")
			builder.WriteString(describe(parts))
			for _, call := range message.ToolCalls {
				name := call.Function.Name
				if mapTool != nil {
					if mapped := mapTool(name); mapped != "" {
						name = mapped
					}
				}
				fmt.Fprintf(&builder, "\n<tool_call id=%q name=%q>%s</tool_call>", call.ID, name, call.Function.Arguments)
			}
		case "tool":
			fmt.Fprintf(&builder, "<message role=\"tool\" tool_call_id=%q>\n", message.ToolCallID)
			builder.WriteString(describe(parts))
		case "system", "developer":
			builder.WriteString("<message role=\"application\">\n")
			builder.WriteString(describe(parts))
		default:
			builder.WriteString("<message role=\"user\">\n")
			builder.WriteString(describe(parts))
		}
		builder.WriteString("\n</message>\n")
	}
	builder.WriteString("</conversation_history>")
	return builder.String(), nil
}

func describe(parts []openai.ContentPart) string {
	var pieces []string
	for _, part := range parts {
		switch part.Type {
		case "text":
			pieces = append(pieces, part.Text)
		case "image_url":
			pieces = append(pieces, "[image]")
		case "file":
			name := ""
			if part.File != nil {
				name = part.File.Filename
			}
			pieces = append(pieces, "[file "+name+"]")
		default:
			pieces = append(pieces, "["+part.Type+"]")
		}
	}
	return strings.Join(pieces, "\n")
}

func withRequirements(parts []openai.ContentPart, requirements string) []openai.ContentPart {
	if requirements == "" {
		return parts
	}
	return append(parts, RequirementsPart(requirements))
}

func textPart(text string) openai.ContentPart {
	return openai.ContentPart{Type: "text", Text: text}
}

// ParseDataURL splits a base64 data: URL into its media type and data.
func ParseDataURL(url string) (string, string, error) {
	rest, found := strings.CutPrefix(url, "data:")
	if !found {
		return "", "", fmt.Errorf("%w: expected a data: or http(s) URL", ErrUnsupported)
	}
	header, data, found := strings.Cut(rest, ",")
	if !found {
		return "", "", fmt.Errorf("%w: malformed data: URL", ErrUnsupported)
	}
	mediaType, encoding, _ := strings.Cut(header, ";")
	if !strings.Contains(";"+encoding, ";base64") {
		return "", "", fmt.Errorf("%w: data: URL is not base64", ErrUnsupported)
	}
	return strings.ToLower(mediaType), data, nil
}
