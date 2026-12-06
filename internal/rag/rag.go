// Package rag calls a RAG service's query endpoint (by default POST /api/v1/rag/query).
// Every query names the agent asking, so one RAG service can serve several agents, each
// from its own database.
package rag

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

type Client struct {
	queryURL string
	agent    string
	http     *http.Client
}

// NewClient queries baseURL + queryPath on behalf of agent, which the RAG service uses to
// pick the agent's database.
func NewClient(baseURL, queryPath, agent string) *Client {
	return &Client{
		queryURL: strings.TrimRight(baseURL, "/") + "/" + strings.TrimLeft(queryPath, "/"),
		agent:    agent,
		http:     &http.Client{Timeout: 90 * time.Second},
	}
}

// queryRequest is the body of a query.
type queryRequest struct {
	Question string `json:"question"`
	// Agent names the agent asking; the RAG service answers from that agent's database.
	Agent string `json:"agent"`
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
	payload, err := json.Marshal(queryRequest{Question: question, Agent: c.agent})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.queryURL, bytes.NewReader(payload))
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

// citationPattern matches source references such as [Doc.pdf, pp. 10-16] in RAG answers.
var citationPattern = regexp.MustCompile(`\s*\[[^\]]*\.(?:pdf|docx?|txt|md)[^\]]*\]`)

// CleanAnswer removes source references and markdown emphasis so the answer reads
// naturally when translated and spoken.
func CleanAnswer(s string) string {
	s = citationPattern.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "**", "")
	return strings.TrimSpace(s)
}
