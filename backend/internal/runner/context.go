package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

type ContextProvider interface {
	ContextManifest(context.Context, string) (ContextManifest, error)
	ContextRefPage(context.Context, string, string, string) (ContextPage, error)
}

type ContextPage struct {
	ID              string `json:"id"`
	Digest          string `json:"content_digest"`
	Text            string `json:"text"`
	Offset          int    `json:"offset"`
	TotalCharacters int    `json:"total_characters"`
	NextCursor      string `json:"next_cursor,omitempty"`
	NextTool        string `json:"next_tool,omitempty"`
}

func PageContext(id, body, cursor string) (ContextPage, error) {
	h := sha256.Sum256([]byte(body))
	digest := hex.EncodeToString(h[:])
	start := 0
	if cursor != "" {
		version, offset, ok := strings.Cut(cursor, ":")
		n, err := strconv.Atoi(offset)
		if !ok || version != digest || err != nil || n < 0 || n%1536 != 0 {
			return ContextPage{}, errors.New("invalid context cursor")
		}
		start = n
	}
	chars := []rune(body)
	if start > len(chars) {
		return ContextPage{}, errors.New("invalid context cursor")
	}
	end := min(start+1536, len(chars))
	page := ContextPage{ID: id, Digest: digest, Text: string(chars[start:end]), Offset: start, TotalCharacters: len(chars)}
	if end < len(chars) {
		page.NextCursor = digest + ":" + strconv.Itoa(end)
		page.NextTool = "read_context_ref"
	}
	return page, nil
}

func contextPrompt(spec RunSpec) string {
	if spec.ContextManifest.Version < 2 {
		return taskInputPrompt(spec)
	}
	header, _ := json.Marshal(spec.ContextManifest)
	return "\n<agentowl_context>\n" + string(header) + "\n</agentowl_context>"
}
