// Package scimclient is a small client for the access point's SCIM subset:
// look a user or group up by id, list with a filter, and set a user's
// active flag. htcondor-iri and the tests use it.
package scimclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Schema URNs the client reads and writes.
const (
	SchemaUserExtension  = "urn:htcondor:params:scim:schemas:extension:access-point:2.0:User"
	SchemaGroupExtension = "urn:htcondor:params:scim:schemas:extension:access-point:2.0:Group"
	schemaPatchOp        = "urn:ietf:params:scim:api:messages:2.0:PatchOp"
)

// Client talks to one SCIM service.
type Client struct {
	// BaseURL is the service root, e.g. https://ap.example.edu/scim/v2.
	BaseURL string
	// Token is the bearer credential: an API key or OAuth2 access token
	// holding scim:read or scim:write.
	Token string
	// HTTP is the client to use; nil means http.DefaultClient.
	HTTP *http.Client
	// NoCache asks for the authoritative answer on every read
	// (Cache-Control: no-cache), skipping the htcondordb mirror.
	NoCache bool
}

// Error is a SCIM error response.
type Error struct {
	Status   int
	ScimType string
	Detail   string
}

func (e *Error) Error() string {
	if e.ScimType != "" {
		return fmt.Sprintf("scim: %d %s: %s", e.Status, e.ScimType, e.Detail)
	}
	return fmt.Sprintf("scim: %d: %s", e.Status, e.Detail)
}

// IsNotFound reports whether err is a 404: no such resource, or a deleted
// user.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

// APState is one access point's state of a user, in multi-AP mode.
type APState struct {
	Name          string `json:"name"`
	Active        bool   `json:"active"`
	DisableReason string `json:"disableReason,omitempty"`
}

// User is a SCIM User as this service represents it.
type User struct {
	ID            string
	UserName      string
	Active        bool
	ExternalID    string
	DisableReason string
	Groups        []string
	APs           []APState
	// Version is meta.version, the strong ETag.
	Version string
	// Age is the Age header of a single-resource read served from the
	// mirror, in seconds; -1 when the source answered.
	Age int
}

// Group is a SCIM Group as this service represents it.
type Group struct {
	ID            string
	Members       []string
	Description   string
	Enabled       bool
	DisableReason string
	Version       string
	Age           int
}

type wireUser struct {
	ID         string `json:"id"`
	UserName   string `json:"userName"`
	Active     bool   `json:"active"`
	ExternalID string `json:"externalId"`
	Groups     []struct {
		Value string `json:"value"`
	} `json:"groups"`
	Ext *struct {
		DisableReason string    `json:"disableReason"`
		APs           []APState `json:"aps"`
	} `json:"urn:htcondor:params:scim:schemas:extension:access-point:2.0:User"`
	Meta struct {
		Version string `json:"version"`
	} `json:"meta"`
}

func (w wireUser) user(age int) User {
	u := User{ID: w.ID, UserName: w.UserName, Active: w.Active, ExternalID: w.ExternalID, Version: w.Meta.Version, Age: age}
	for _, g := range w.Groups {
		u.Groups = append(u.Groups, g.Value)
	}
	if w.Ext != nil {
		u.DisableReason, u.APs = w.Ext.DisableReason, w.Ext.APs
	}
	return u
}

type wireGroup struct {
	ID      string `json:"id"`
	Members []struct {
		Value string `json:"value"`
	} `json:"members"`
	Ext *struct {
		Description   string `json:"description"`
		Enabled       *bool  `json:"enabled"`
		DisableReason string `json:"disableReason"`
	} `json:"urn:htcondor:params:scim:schemas:extension:access-point:2.0:Group"`
	Meta struct {
		Version string `json:"version"`
	} `json:"meta"`
}

func (w wireGroup) group(age int) Group {
	g := Group{ID: w.ID, Enabled: true, Version: w.Meta.Version, Age: age}
	for _, m := range w.Members {
		g.Members = append(g.Members, m.Value)
	}
	if w.Ext != nil {
		g.Description, g.DisableReason = w.Ext.Description, w.Ext.DisableReason
		if w.Ext.Enabled != nil {
			g.Enabled = *w.Ext.Enabled
		}
	}
	return g
}

func (c *Client) do(ctx context.Context, method, path string, body any, hdr map[string]string, out any) (http.Header, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(c.BaseURL, "/")+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/scim+json")
	if body != nil {
		req.Header.Set("Content-Type", "application/scim+json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if c.NoCache && method == http.MethodGet {
		req.Header.Set("Cache-Control", "no-cache")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		var e struct {
			ScimType string `json:"scimType"`
			Detail   string `json:"detail"`
		}
		_ = json.Unmarshal(data, &e)
		return resp.Header, &Error{Status: resp.StatusCode, ScimType: e.ScimType, Detail: e.Detail}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.Header, fmt.Errorf("scim: decoding %s %s: %w", method, path, err)
		}
	}
	return resp.Header, nil
}

func ageOf(h http.Header) int {
	if a, err := strconv.Atoi(h.Get("Age")); err == nil {
		return a
	}
	return -1
}

// GetUser reads one user. A deleted or unknown user is an error IsNotFound
// accepts.
func (c *Client) GetUser(ctx context.Context, id string) (*User, error) {
	var w wireUser
	h, err := c.do(ctx, http.MethodGet, "/Users/"+url.PathEscape(id), nil, nil, &w)
	if err != nil {
		return nil, err
	}
	u := w.user(ageOf(h))
	return &u, nil
}

// pageSize is how many resources one list request asks for.
const pageSize = 100

// FindUsers lists the users a SCIM filter selects ("" for all), paging
// through the whole result.
func (c *Client) FindUsers(ctx context.Context, filter string) ([]User, error) {
	var out []User
	err := c.list(ctx, "/Users", filter, func(raw json.RawMessage) error {
		var w wireUser
		if err := json.Unmarshal(raw, &w); err != nil {
			return err
		}
		out = append(out, w.user(-1))
		return nil
	})
	return out, err
}

// GetGroup reads one group.
func (c *Client) GetGroup(ctx context.Context, id string) (*Group, error) {
	var w wireGroup
	h, err := c.do(ctx, http.MethodGet, "/Groups/"+url.PathEscape(id), nil, nil, &w)
	if err != nil {
		return nil, err
	}
	g := w.group(ageOf(h))
	return &g, nil
}

// FindGroups lists the groups a SCIM filter selects ("" for all).
func (c *Client) FindGroups(ctx context.Context, filter string) ([]Group, error) {
	var out []Group
	err := c.list(ctx, "/Groups", filter, func(raw json.RawMessage) error {
		var w wireGroup
		if err := json.Unmarshal(raw, &w); err != nil {
			return err
		}
		out = append(out, w.group(-1))
		return nil
	})
	return out, err
}

func (c *Client) list(ctx context.Context, path, filter string, each func(json.RawMessage) error) error {
	start := 1
	for {
		q := url.Values{}
		if filter != "" {
			q.Set("filter", filter)
		}
		q.Set("startIndex", strconv.Itoa(start))
		q.Set("count", strconv.Itoa(pageSize))
		var page struct {
			TotalResults int               `json:"totalResults"`
			Resources    []json.RawMessage `json:"Resources"`
		}
		if _, err := c.do(ctx, http.MethodGet, path+"?"+q.Encode(), nil, nil, &page); err != nil {
			return err
		}
		for _, r := range page.Resources {
			if err := each(r); err != nil {
				return err
			}
		}
		start += len(page.Resources)
		if len(page.Resources) == 0 || start > page.TotalResults {
			return nil
		}
	}
}

// SetActive enables or disables a user, with reason as the disableReason
// when disabling ("" keeps the current one, or the server's default). With
// ifMatch set the write is conditional: a user changed since that version
// was read answers 412. It returns the user as the write left it.
func (c *Client) SetActive(ctx context.Context, id string, active bool, reason, ifMatch string) (*User, error) {
	ops := []map[string]any{{"op": "replace", "path": "active", "value": active}}
	if !active && reason != "" {
		ops = append(ops, map[string]any{"op": "replace", "path": SchemaUserExtension + ":disableReason", "value": reason})
	}
	hdr := map[string]string{}
	if ifMatch != "" {
		hdr["If-Match"] = ifMatch
	}
	var w wireUser
	if _, err := c.do(ctx, http.MethodPatch, "/Users/"+url.PathEscape(id),
		map[string]any{"schemas": []string{schemaPatchOp}, "Operations": ops}, hdr, &w); err != nil {
		return nil, err
	}
	u := w.user(-1)
	return &u, nil
}

// QuoteFilterValue renders s as a SCIM filter string literal: a JSON string,
// so a value with a quote or a backslash is compared, never parsed as part
// of the filter.
func QuoteFilterValue(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
