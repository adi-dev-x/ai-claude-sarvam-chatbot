// Package rag calls the RAG service's single query endpoint (POST /api/v1/rag/query).
package rag

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const queryPath = "/api/v1/rag/query"

type Client struct {
	baseURL string
	http    *http.Client
}

func NewClient(baseURL string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    &http.Client{Timeout: 90 * time.Second},
	}
}

type Source struct {
	Document       string  `json:"document"`
	DocumentID     string  `json:"document_id"`
	Page           int     `json:"page"`
	PageEnd        int     `json:"page_end"`
	ChunkID        string  `json:"chunk_id"`
	ChunkIndex     int     `json:"chunk_index"`
	RelevanceScore float64 `json:"relevance_score"`
	Content        string  `json:"content"`
}

type Response struct {
	Success  bool     `json:"success"`
	Question string   `json:"question"`
	Answer   string   `json:"answer"`
	Sources  []Source `json:"sources"`
	Model    string   `json:"model"`
	Provider string   `json:"provider"`
}

// Query asks the RAG service a question and returns its answer (in English).
func (c *Client) Query(ctx context.Context, question string) (*Response, error) {
	payload, err := json.Marshal(map[string]string{"question": question})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+queryPath, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("rag service unreachable: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("rag service returned %d: %s", resp.StatusCode, truncate(string(body), 300))
	}

	var result Response
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("rag service returned an unreadable body: %w", err)
	}
	if !result.Success || strings.TrimSpace(result.Answer) == "" {
		return nil, fmt.Errorf("rag service returned no answer")
	}
	return &result, nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
