package integration

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestModelRequestSizeIsIndependentOfResponseLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		size, err := io.Copy(io.Discard, r.Body)
		if err != nil || size <= 4<<20 {
			t.Errorf("large request was not delivered: %d, %v", size, err)
		}
		writeJSON(t, w, chatFixture("ok", nil, "stop"))
	}))
	defer server.Close()
	request := ChatRequest{Messages: []ChatMessage{{Role: "user", Content: strings.Repeat("x", 5<<20)}}, MaxTokens: 64}
	for _, limit := range []int64{1024, 1} {
		model, err := NewModelClient(ModelConfig{BaseURL: server.URL, Model: "test", MaxResponseBytes: limit})
		if err != nil {
			t.Fatal(err)
		}
		response, err := model.Complete(context.Background(), request)
		if limit == 1 {
			if !errors.Is(err, ErrResponseTooLarge) {
				t.Fatalf("response protection lost: %v", err)
			}
		} else if err != nil || response.Message.Content != "ok" {
			t.Fatalf("large request rejected: %v, %v", response, err)
		}
	}
}
