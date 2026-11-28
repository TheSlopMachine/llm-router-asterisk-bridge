package transcript

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
)

// ErrUnsupported marks input that Claude Code cannot take.
var ErrUnsupported = errors.New("unsupported input")

// Block is one Anthropic content block.
type Block = map[string]any

const historyIntro = "This conversation started before this session. " +
	"Its earlier messages are below. Treat them as the real history and continue from its end.\n\n"

// Blocks converts the parts of a user message to content blocks.
func Blocks(parts []openai.ContentPart) ([]Block, error) {
	var blocks []Block
	for _, part := range parts {
		switch part.Type {
		case "text":
			if part.Text != "" {
				blocks = append(blocks, Block{"type": "text", "text": part.Text})
			}
		case "image_url":
			if part.ImageURL == nil {
				return nil, fmt.Errorf("%w: image part without url", ErrUnsupported)
			}
			block, err := imageBlock(part.ImageURL.URL)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, block)
		case "file":
			if part.File == nil {
				return nil, fmt.Errorf("%w: file part without data", ErrUnsupported)
			}
			block, err := documentBlock(*part.File)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, block)
		default:
			return nil, fmt.Errorf("%w: %s parts", ErrUnsupported, part.Type)
		}
	}
	return blocks, nil
}

// TailBlocks converts the user and system messages that follow the last
// reply into the content of one user turn. Requirements, when set, end the
// turn as a separate block.
func TailBlocks(messages []openai.Message, requirements string) ([]Block, error) {
	var blocks []Block
	for _, message := range messages {
		switch message.Role {
		case "user":
			parts, err := message.Parts()
			if err != nil {
				return nil, err
			}
			converted, err := Blocks(parts)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, converted...)
		case "system", "developer":
			text, err := message.Text()
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, Block{"type": "text", "text": "<application_note>\n" + text + "\n</application_note>"})
		default:
			return nil, fmt.Errorf("%w: %s message after the last reply", ErrUnsupported, message.Role)
		}
	}
	return withRequirements(blocks, requirements), nil
}

// Fresh builds the first user turn of a new session for a conversation
// whose earlier part has no session: the history becomes text, the tail
// stays real content.
func Fresh(history, tail []openai.Message, requirements string) ([]Block, error) {
	if len(tail) > 0 && tail[0].Role == "tool" {
		// Tool results answer calls inside the history, so they join it.
		history = append(append([]openai.Message{}, history...), tail...)
		tail = nil
	}
	text, err := History(history)
	if err != nil {
		return nil, err
	}
	blocks := []Block{{"type": "text", "text": historyIntro + text}}
	if len(tail) == 0 {
		blocks = append(blocks, Block{"type": "text", "text": "Continue the conversation from the end of the history."})
		return withRequirements(blocks, requirements), nil
	}
	rest, err := TailBlocks(tail, requirements)
	if err != nil {
		return nil, err
	}
	return append(blocks, rest...), nil
}

// History renders messages as a text transcript. Images and files become
// placeholders.
func History(messages []openai.Message) (string, error) {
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
				fmt.Fprintf(&builder, "\n<tool_call id=%q name=%q>%s</tool_call>", call.ID, call.Function.Name, call.Function.Arguments)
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

func withRequirements(blocks []Block, requirements string) []Block {
	if requirements == "" {
		return blocks
	}
	return append(blocks, Block{"type": "text", "text": "<reply_requirements>\n" + requirements + "\n</reply_requirements>"})
}

func imageBlock(url string) (Block, error) {
	if strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "https://") {
		return Block{"type": "image", "source": Block{"type": "url", "url": url}}, nil
	}
	mediaType, data, err := ParseDataURL(url)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(mediaType, "image/") {
		return nil, fmt.Errorf("%w: image of type %s", ErrUnsupported, mediaType)
	}
	return Block{"type": "image", "source": Block{"type": "base64", "media_type": mediaType, "data": data}}, nil
}

func documentBlock(file openai.FilePart) (Block, error) {
	mediaType, data, err := ParseDataURL(file.FileData)
	if err != nil {
		return nil, err
	}
	switch {
	case mediaType == "application/pdf":
		block := Block{"type": "document", "source": Block{"type": "base64", "media_type": mediaType, "data": data}}
		if file.Filename != "" {
			block["title"] = file.Filename
		}
		return block, nil
	case strings.HasPrefix(mediaType, "text/"):
		decoded, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			return nil, fmt.Errorf("%w: file data is not base64", ErrUnsupported)
		}
		block := Block{"type": "document", "source": Block{"type": "text", "media_type": "text/plain", "data": string(decoded)}}
		if file.Filename != "" {
			block["title"] = file.Filename
		}
		return block, nil
	default:
		return nil, fmt.Errorf("%w: file of type %s", ErrUnsupported, mediaType)
	}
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
