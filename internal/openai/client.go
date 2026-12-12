package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"pr-agent-go/internal/httpapi"
)

type Client struct {
	API   httpapi.Client
	Model string
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

func (c Client) Complete(ctx context.Context, instructions, input string) (string, error) {
	payload := struct {
		Model    string    `json:"model"`
		Messages []message `json:"messages"`
	}{
		Model: c.Model,
		Messages: []message{
			{Role: "system", Content: instructions},
			{Role: "user", Content: input},
		},
	}

	data, _, err := c.API.Do(ctx, http.MethodPost, "/chat/completions", nil, payload, 1<<20)
	if err != nil {
		return "", err
	}
	var result struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
				Refusal string `json:"refusal"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return "", fmt.Errorf("invalid OpenAI-compatible response: %w", err)
	}
	if len(result.Choices) == 0 {
		return "", fmt.Errorf("the model returned no choices")
	}
	first := result.Choices[0]
	if first.FinishReason != "stop" || first.Message.Refusal != "" {
		return "", fmt.Errorf("the model did not finish with a usable answer")
	}
	content := strings.TrimSpace(first.Message.Content)
	if content == "" || len(content) > 60_000 {
		return "", fmt.Errorf("the model answer is empty or exceeds 60000 bytes")
	}
	return content, nil
}
