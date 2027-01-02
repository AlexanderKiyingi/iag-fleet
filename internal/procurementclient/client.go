// Package procurementclient is fleet's outbound HTTP client for the
// iag-procurement service. Fleet uses it to reconcile a fuel request against
// the sourcing requisition procurement imports from the
// fleet.fuel.request_approved event — i.e. to read back procurement's approval
// state for display on the fuel request.
//
// Authentication uses the platform client_credentials flow: a cached service
// token (aud=iag.procurement) is attached to every request via the shared
// serviceauth client, the same pattern as warehouseclient.
package procurementclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	platformserviceauth "github.com/alvor-technologies/iag-platform-go/serviceauth"
)

// ErrRequisitionNotFound is returned when procurement has no requisition imported
// for the given origin reference (HTTP 404) — e.g. the bridge has not yet
// processed the approval event.
var ErrRequisitionNotFound = errors.New("procurement: no requisition for origin ref")

// tokenSource attaches a bearer token to outbound requests. *serviceauth.Client
// satisfies it; tests can substitute a fake.
type tokenSource interface {
	AuthorizeRequest(ctx context.Context, req *http.Request) error
}

// Client talks to a single iag-procurement instance.
type Client struct {
	baseURL string
	http    *http.Client
	tokens  tokenSource
}

// Options configures a Client.
type Options struct {
	BaseURL string
	// Audience is the procurement audience the service token is minted for.
	Audience string
	// TokenURL / ClientID / ClientSecret configure the client_credentials flow.
	TokenURL     string
	ClientID     string
	ClientSecret string
	// HTTPClient overrides the default (10s timeout). Optional.
	HTTPClient *http.Client
	// Tokens overrides the token source. Optional; primarily for tests.
	Tokens tokenSource
}

// New builds a Client. It panics only if the embedded serviceauth client can't
// be constructed (missing credentials) AND no Tokens override was supplied —
// callers should gate construction on config.ProcurementIntegrationEnabled.
func New(opts Options) *Client {
	httpC := opts.HTTPClient
	if httpC == nil {
		httpC = &http.Client{Timeout: 10 * time.Second}
	}
	tokens := opts.Tokens
	if tokens == nil {
		tokens = platformserviceauth.NewClient(platformserviceauth.Options{
			TokenURL:     opts.TokenURL,
			ClientID:     opts.ClientID,
			ClientSecret: opts.ClientSecret,
			Audience:     opts.Audience,
			HTTPClient:   httpC,
		})
	}
	return &Client{
		baseURL: strings.TrimRight(opts.BaseURL, "/"),
		http:    httpC,
		tokens:  tokens,
	}
}

// Requisition is the subset of a procurement requisition fleet cares about for
// reconciliation.
type Requisition struct {
	ID       string  `json:"id"`
	DocNo    string  `json:"docNo"`
	Status   string  `json:"status"`
	Total    float64 `json:"total"`
	Currency string  `json:"currency"`
}

// GetRequisitionByOrigin resolves the requisition procurement imported for a
// fleet origin reference (the FREQ id). Returns ErrRequisitionNotFound when the
// bridge has not yet created one.
func (c *Client) GetRequisitionByOrigin(ctx context.Context, originRef string) (Requisition, error) {
	q := url.Values{}
	q.Set("system", "fleet")
	q.Set("ref", originRef)
	var out Requisition
	err := c.do(ctx, http.MethodGet, "/api/v1/requisitions/by-origin?"+q.Encode(), &out)
	return out, err
}

// MayApprove asks whether a person may approve this amount for their
// department: Procurement keeps the list of who may approve how much. reason
// is the refusal to show them, "" when they may. amount is in base currency.
// A Procurement without the list yet answers 404: nothing is limited.
func (c *Client) MayApprove(ctx context.Context, department, email string, roles []string, amount float64) (reason string, err error) {
	body := map[string]any{"department": department, "email": email, "roles": roles, "amount": amount}
	var out struct {
		Allowed bool   `json:"allowed"`
		Reason  string `json:"reason"`
	}
	err = c.send(ctx, http.MethodPost, "/api/v1/approval-limits/check", body, &out)
	switch {
	case errors.Is(err, ErrRequisitionNotFound):
		return "", nil
	case err != nil:
		return "", err
	case out.Allowed:
		return "", nil
	case out.Reason == "":
		return "You may not approve this amount.", nil
	}
	return out.Reason, nil
}

// Check signs in to procurement and asks for a request that cannot exist, the
// same call a fuel request makes. "Not found" is the healthy answer.
func (c *Client) Check(ctx context.Context) error {
	if _, err := c.GetRequisitionByOrigin(ctx, "connection-check"); err != nil && !errors.Is(err, ErrRequisitionNotFound) {
		return err
	}
	return nil
}

// BaseURL is the procurement address in use.
func (c *Client) BaseURL() string { return c.baseURL }

func (c *Client) do(ctx context.Context, method, path string, out any) error {
	return c.send(ctx, method, path, nil, out)
}

func (c *Client) send(ctx context.Context, method, path string, body, out any) error {
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("procurement: encode request: %w", err)
		}
		payload = bytes.NewReader(raw)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, payload)
	if err != nil {
		return fmt.Errorf("procurement: build request: %w", err)
	}
	if body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	httpReq.Header.Set("Accept", "application/json")
	if err := c.tokens.AuthorizeRequest(ctx, httpReq); err != nil {
		return fmt.Errorf("procurement: authorize: %w", err)
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return fmt.Errorf("procurement: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	switch {
	case resp.StatusCode == http.StatusNotFound:
		return ErrRequisitionNotFound
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return fmt.Errorf("procurement: %s %s: status %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	if out != nil && len(respBody) > 0 {
		if err := json.Unmarshal(respBody, out); err != nil {
			return fmt.Errorf("procurement: decode response: %w", err)
		}
	}
	return nil
}
