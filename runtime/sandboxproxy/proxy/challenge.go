package proxy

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

// AuthChallengeRequest is the generic protocol sent by Relay's embedded sandbox
// proxy to the control plane (e.g. Steer) to trigger an interactive approval or
// authorization card for the task initiator.
type AuthChallengeRequest struct {
	Kind       string `json:"kind"`               // "approval" | "url"
	Provider   string `json:"provider,omitempty"` // tool or auth provider name
	Title      string `json:"title,omitempty"`
	Summary    string `json:"summary"`
	AuthURL    string `json:"auth_url,omitempty"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
}

// AuthChallengeResponse is returned by the control plane when creating or
// polling a challenge.
type AuthChallengeResponse struct {
	ID        string `json:"id"`
	Status    string `json:"status"` // "pending" | "approved" | "rejected" | "expired"
	DecidedBy string `json:"decided_by,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

func (s *Server) requestChallenge(ctx context.Context, rawToken string, req AuthChallengeRequest) (AuthChallengeResponse, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(s.cfg.ChallengeURL), "/")
	if baseURL == "" {
		return AuthChallengeResponse{}, fmt.Errorf("challenge_url is not configured")
	}
	timeoutSec := req.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = s.cfg.ChallengeTimeoutSec
	}
	if timeoutSec <= 0 {
		timeoutSec = 120
	}
	req.TimeoutSec = timeoutSec

	waitCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	client := &http.Client{Timeout: 35 * time.Second}
	bodyBytes, err := json.Marshal(req)
	if err != nil {
		return AuthChallengeResponse{}, err
	}
	createReq, err := http.NewRequestWithContext(waitCtx, http.MethodPost, baseURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return AuthChallengeResponse{}, err
	}
	createReq.Header.Set("Content-Type", "application/json")
	createReq.Header.Set("X-Relay-Run-Token", rawToken)

	resp, err := client.Do(createReq)
	if err != nil {
		return AuthChallengeResponse{}, fmt.Errorf("create challenge: %w", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode >= 400 {
		return AuthChallengeResponse{}, fmt.Errorf("create challenge HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var out AuthChallengeResponse
	if err := json.Unmarshal(respBody, &out); err != nil {
		return AuthChallengeResponse{}, fmt.Errorf("decode challenge response: %w", err)
	}
	if out.Status != "" && out.Status != "pending" {
		return out, nil
	}
	if out.ID == "" {
		return AuthChallengeResponse{}, fmt.Errorf("control plane returned empty challenge id")
	}

	pollURL := fmt.Sprintf("%s/%s?wait=25", baseURL, out.ID)
	for {
		if waitCtx.Err() != nil {
			return AuthChallengeResponse{ID: out.ID, Status: "expired", Reason: "approval timed out"}, nil
		}
		pollReq, err := http.NewRequestWithContext(waitCtx, http.MethodGet, pollURL, nil)
		if err != nil {
			return AuthChallengeResponse{}, err
		}
		pollReq.Header.Set("X-Relay-Run-Token", rawToken)
		pResp, err := client.Do(pollReq)
		if err != nil {
			if waitCtx.Err() != nil {
				return AuthChallengeResponse{ID: out.ID, Status: "expired", Reason: "approval timed out"}, nil
			}
			time.Sleep(time.Second)
			continue
		}
		pBody, _ := io.ReadAll(pResp.Body)
		pResp.Body.Close()
		if pResp.StatusCode >= 400 {
			return AuthChallengeResponse{}, fmt.Errorf("poll challenge HTTP %d: %s", pResp.StatusCode, strings.TrimSpace(string(pBody)))
		}
		var polled AuthChallengeResponse
		if err := json.Unmarshal(pBody, &polled); err != nil {
			return AuthChallengeResponse{}, fmt.Errorf("decode poll response: %w", err)
		}
		if polled.Status != "" && polled.Status != "pending" {
			return polled, nil
		}
	}
}
