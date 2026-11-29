package claudecode

import (
	"testing"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/openai"
)

func TestBlocksConvertImagesAndDocuments(t *testing.T) {
	parts := []openai.ContentPart{
		{Type: "text", Text: "look"},
		{Type: "image_url", ImageURL: &openai.ImageURL{URL: "data:image/png;base64,AAAA"}},
		{Type: "image_url", ImageURL: &openai.ImageURL{URL: "https://example.com/a.png"}},
		{Type: "file", File: &openai.FilePart{Filename: "a.pdf", FileData: "data:application/pdf;base64,JVBE"}},
	}
	blocks, err := Blocks(parts)
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 4 || blocks[1]["type"] != "image" || blocks[3]["type"] != "document" {
		t.Fatalf("unexpected blocks: %v", blocks)
	}
	if _, err := Blocks([]openai.ContentPart{{Type: "input_audio", InputAudio: &openai.InputAudio{Data: "AA"}}}); err == nil {
		t.Fatal("audio passed")
	}
}
