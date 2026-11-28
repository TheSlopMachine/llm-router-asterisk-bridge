// Package transcript turns chat messages into stable hashes and into the
// content blocks Claude Code reads.
//
// A prefix hash identifies a conversation up to one message. The bridge
// stores the hash of every reply it produced. A later request whose prefix
// hash matches continues that conversation instead of sending the history
// again.
package transcript

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
)

// Hash identifies a conversation prefix.
type Hash [32]byte

// String returns the hex form.
func (h Hash) String() string { return hex.EncodeToString(h[:]) }

// ParseHash reads the hex form.
func ParseHash(text string) (Hash, bool) {
	var h Hash
	decoded, err := hex.DecodeString(text)
	if err != nil || len(decoded) != len(h) {
		return h, false
	}
	copy(h[:], decoded)
	return h, true
}

// Split separates the leading system and developer messages from the rest.
// Their texts join into the system prompt of the conversation.
func Split(messages []openai.Message) (string, []openai.Message, error) {
	var system []string
	index := 0
	for ; index < len(messages); index++ {
		role := messages[index].Role
		if role != "system" && role != "developer" {
			break
		}
		text, err := messages[index].Text()
		if err != nil {
			return "", nil, err
		}
		system = append(system, text)
	}
	return strings.Join(system, "\n\n"), messages[index:], nil
}

// Seed starts the hash chain of a conversation with its system prompt.
// A different system prompt starts a different conversation.
func Seed(system string) Hash {
	return sha256.Sum256([]byte("asterisk-bridge/1\x00" + system))
}

// Prefixes returns the hash after each message: element i covers
// messages[0..i].
func Prefixes(seed Hash, messages []openai.Message) ([]Hash, error) {
	hashes := make([]Hash, len(messages))
	previous := seed
	for index, message := range messages {
		next, err := Next(previous, message)
		if err != nil {
			return nil, err
		}
		hashes[index] = next
		previous = next
	}
	return hashes, nil
}

// Next extends a prefix hash by one message.
func Next(previous Hash, message openai.Message) (Hash, error) {
	canonical, err := canonicalize(message)
	if err != nil {
		return Hash{}, err
	}
	encoded, err := json.Marshal(canonical)
	if err != nil {
		return Hash{}, err
	}
	digest := sha256.New()
	digest.Write(previous[:])
	digest.Write(encoded)
	var next Hash
	copy(next[:], digest.Sum(nil))
	return next, nil
}

// AssistantMessage builds the message a client sends back for a reply.
func AssistantMessage(text string, calls []openai.ToolCall) openai.Message {
	message := openai.Message{Role: "assistant", ToolCalls: calls}
	if text != "" {
		message.Content = openai.TextContent(text)
	}
	return message
}

// CanonicalArguments normalizes a JSON argument string: key order and
// whitespace never change the hash. Invalid JSON stays as it is.
func CanonicalArguments(arguments string) string {
	decoder := json.NewDecoder(strings.NewReader(arguments))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil || decoder.More() {
		return arguments
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return arguments
	}
	return strings.TrimSuffix(buffer.String(), "\n")
}

type canonicalMessage struct {
	Role   string          `json:"r"`
	Parts  []canonicalPart `json:"p,omitempty"`
	Calls  []canonicalCall `json:"c,omitempty"`
	CallID string          `json:"i,omitempty"`
}

type canonicalPart struct {
	Kind  string `json:"k"`
	Value string `json:"v"`
}

type canonicalCall struct {
	ID        string `json:"i"`
	Name      string `json:"n"`
	Arguments string `json:"a"`
}

func canonicalize(message openai.Message) (canonicalMessage, error) {
	role := message.Role
	if role == "developer" {
		role = "system"
	}
	result := canonicalMessage{Role: role}
	if role == "assistant" {
		// Clients trim or keep the whitespace around a reply; the text
		// inside decides.
		text, err := message.Text()
		if err != nil {
			return result, err
		}
		if trimmed := strings.TrimSpace(text); trimmed != "" {
			result.Parts = []canonicalPart{{Kind: "t", Value: trimmed}}
		}
		for _, call := range message.ToolCalls {
			result.Calls = append(result.Calls, canonicalCall{
				ID:        call.ID,
				Name:      call.Function.Name,
				Arguments: CanonicalArguments(call.Function.Arguments),
			})
		}
		return result, nil
	}
	parts, err := message.Parts()
	if err != nil {
		return result, err
	}
	for _, part := range parts {
		result.Parts = append(result.Parts, canonicalizePart(part))
	}
	if role == "tool" {
		result.CallID = message.ToolCallID
	}
	return result, nil
}

func canonicalizePart(part openai.ContentPart) canonicalPart {
	switch part.Type {
	case "text":
		return canonicalPart{Kind: "t", Value: part.Text}
	case "image_url":
		if part.ImageURL == nil {
			return canonicalPart{Kind: "i"}
		}
		return canonicalPart{Kind: "i", Value: digest(part.ImageURL.URL)}
	case "file":
		if part.File == nil {
			return canonicalPart{Kind: "f"}
		}
		return canonicalPart{Kind: "f", Value: digest(part.File.Filename + "\x00" + part.File.FileData)}
	case "input_audio":
		if part.InputAudio == nil {
			return canonicalPart{Kind: "a"}
		}
		return canonicalPart{Kind: "a", Value: digest(part.InputAudio.Data)}
	default:
		return canonicalPart{Kind: "x:" + part.Type}
	}
}

func digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}
