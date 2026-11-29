package claudecode

import (
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/transcript"
)

// Block is one Anthropic content block.
type Block = map[string]any

// Blocks converts user content to the content blocks Claude Code reads.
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
				return nil, fmt.Errorf("%w: image part without url", transcript.ErrUnsupported)
			}
			block, err := imageBlock(part.ImageURL.URL)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, block)
		case "file":
			if part.File == nil {
				return nil, fmt.Errorf("%w: file part without data", transcript.ErrUnsupported)
			}
			block, err := documentBlock(*part.File)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, block)
		default:
			return nil, fmt.Errorf("%w: %s parts", transcript.ErrUnsupported, part.Type)
		}
	}
	return blocks, nil
}

func imageBlock(url string) (Block, error) {
	if strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "https://") {
		return Block{"type": "image", "source": Block{"type": "url", "url": url}}, nil
	}
	mediaType, data, err := transcript.ParseDataURL(url)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(mediaType, "image/") {
		return nil, fmt.Errorf("%w: image of type %s", transcript.ErrUnsupported, mediaType)
	}
	return Block{"type": "image", "source": Block{"type": "base64", "media_type": mediaType, "data": data}}, nil
}

func documentBlock(file openai.FilePart) (Block, error) {
	mediaType, data, err := transcript.ParseDataURL(file.FileData)
	if err != nil {
		return nil, err
	}
	var block Block
	switch {
	case mediaType == "application/pdf":
		block = Block{"type": "document", "source": Block{"type": "base64", "media_type": mediaType, "data": data}}
	case strings.HasPrefix(mediaType, "text/"):
		decoded, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			return nil, fmt.Errorf("%w: file data is not base64", transcript.ErrUnsupported)
		}
		block = Block{"type": "document", "source": Block{"type": "text", "media_type": "text/plain", "data": string(decoded)}}
	default:
		return nil, fmt.Errorf("%w: file of type %s", transcript.ErrUnsupported, mediaType)
	}
	if file.Filename != "" {
		block["title"] = file.Filename
	}
	return block, nil
}
