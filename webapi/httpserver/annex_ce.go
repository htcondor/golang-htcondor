// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package httpserver

// Annexes on HTCondor-CEs (annex.KindCE). The glidein is a grid job the
// access point's gridmanager sends to the CE's schedd, as the user,
// authenticated with a SciToken this server signs for the job's owner:
// the built-in identity provider's RSA key, published in its JWKS, signs
// it, under an issuer of its own (ceIssuerPath) whose discovery document
// points at that JWKS. The CE trusts the issuer and maps each subject to
// an account in its SCITOKENS mapfile.
//
// The token is spooled into the job's sandbox beside the glidein, so
// the gridmanager, which runs as the job's owner, can read it, and the
// job's ScitokensFile names it there (annex.CETokenFile). It is not sent
// on to the CE.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/annex"
	"github.com/htcondor/golang-htcondor/webapi/knobs"
)

const (
	// ceIssuerPath is the path of the issuer CE SciTokens name, under the
	// identity provider's issuer; ceDiscoveryPath its discovery document,
	// where a SciTokens library looks for it.
	ceIssuerPath    = "/scitokens"
	ceDiscoveryPath = ceIssuerPath + "/.well-known/openid-configuration"
	// idpJWKSPath is the identity provider's JWKS.
	idpJWKSPath = "/idp/.well-known/jwks.json"
	// idpKeyID is the kid of the identity provider's one key.
	idpKeyID = "idp-key-1"
)

// The AnnexNote codes of HTCondor-CEs left out of the listing.
const (
	// AnnexNoteCENeedsIssuer: this server has no https issuer to sign
	// their tokens under.
	AnnexNoteCENeedsIssuer = "ce_needs_issuer"
	// AnnexNoteCETokenLifetime: HTTP_API_JOB_IDTOKEN_MAX_LIFETIME cannot
	// cover a glidein's queue allowance and an hour, and the token is not
	// renewed.
	AnnexNoteCETokenLifetime = "ce_token_lifetime"
)

// AnnexCEStatus is an HTCondor-CE's address.
type AnnexCEStatus struct {
	Schedd    string `json:"schedd"`
	Collector string `json:"collector"`
}

// ceIssuer is the issuer CE SciTokens name, or why there is none: no
// identity provider to sign with, or one whose issuer is not https,
// which a SciTokens library refuses.
func (h *Handler) ceIssuer() (string, *annexError) {
	if h.idpProvider == nil || h.idpProvider.privateKey == nil {
		return "", annexRefusal(http.StatusServiceUnavailable,
			"An HTCondor-CE annex needs a SciToken signed by this server's identity provider, which is off (%s)",
			knobs.EnableIDP.Name())
	}
	base := strings.TrimSuffix(h.idpProvider.config.AccessTokenIssuer, "/")
	if u, err := url.Parse(base); err != nil || u.Scheme != "https" || u.Host == "" {
		return "", annexRefusal(http.StatusServiceUnavailable,
			"An HTCondor-CE annex needs a SciToken from an https issuer, and this server's identity provider names %q (%s)",
			base, knobs.IDPIssuer.Name())
	}
	return base + ceIssuerPath, nil
}

// handleCEIssuerMetadata serves the CE token issuer's discovery
// document: its issuer, and the identity provider's JWKS.
func (h *Handler) handleCEIssuerMetadata(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	issuer, refusal := h.ceIssuer()
	if refusal != nil {
		h.writeError(w, http.StatusNotFound, "No metadata document is served at "+r.URL.Path)
		return
	}
	base := strings.TrimSuffix(issuer, ceIssuerPath)
	h.writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                issuer,
		"jwks_uri":                              base + idpJWKSPath,
		"id_token_signing_alg_values_supported": []string{"RS256"},
	})
}

// callerGroups are the caller's groups, as HTTP_API_JOB_IDTOKEN_GROUPS
// reads them: the browser session's, else this machine's account
// database's; answered is false when neither can say.
func (h *Handler) callerGroups(c *annexCaller) (groups []string, answered bool) {
	if c.session != nil {
		return c.session.Groups, true
	}
	return h.liveGroupsFor(c.ctx, c.actor)
}

// ceAllows reports whether the caller is in one of ce's groups. Nobody
// is when it names none; everyone is when it names *.
func ceAllows(ce annex.CE, groups []string, answered bool) bool {
	if slices.Contains(ce.Groups, jobIDTokenEveryone) {
		return true
	}
	return answered && groupListMatches(ce.Groups, groups)
}

// ceTargets are the HTCondor-CEs the caller may launch on, or a note
// that none is offered for want of an issuer. A CE the caller is not
// allowed is left out without a word.
func (h *Handler) ceTargets(c *annexCaller) ([]*annexTarget, []AnnexNote) {
	if len(h.annexCEs) == 0 {
		return nil, nil
	}
	groups, answered := h.callerGroups(c)
	var allowed []annex.CE
	for _, ce := range h.annexCEs {
		if ceAllows(ce, groups, answered) {
			allowed = append(allowed, ce)
		}
	}
	if len(allowed) == 0 {
		return nil, nil
	}
	if _, refusal := h.ceIssuer(); refusal != nil {
		return nil, []AnnexNote{{AnnexNoteCENeedsIssuer, "HTCondor-CEs are not offered: " + refusal.msg + "."}}
	}
	if h.ceMaxHours() < 1 {
		return nil, []AnnexNote{{AnnexNoteCETokenLifetime, fmt.Sprintf("HTCondor-CEs are not offered: a CE glidein's "+
			"SciToken, which is not renewed, has to cover %d hours in the CE's queue and at least an hour of running, "+
			"and this access point's limit is %d seconds (%s).", annex.QueueWaitSeconds/3600,
			int64(h.jobIDTokenMaxLifetimeOrDefault()/time.Second), knobs.JobIDTokenMaxLifetime.Name())}}
	}
	queues := annex.CEQueues()
	for i := range queues {
		queues[i].MaxHours = h.ceMaxHours()
	}
	out := make([]*annexTarget, 0, len(allowed))
	for i := range allowed {
		ce := allowed[i]
		out = append(out, &annexTarget{ce: &ce, view: AnnexCluster{
			ID: annex.ClusterID(annex.KindCE, ce.Name), Kind: annex.KindCE, Name: ce.Name, Title: ce.Label,
			Ready: true, Queues: slices.Clone(queues), DefaultQueue: annex.CEQueue,
			DefaultAnnexName: annex.DefaultAnnexName(ce.Name, c.owner),
			CE:               &AnnexCEStatus{Schedd: ce.Schedd, Collector: ce.Collector},
		}})
	}
	return out, nil
}

// ceMaxHours is the most hours a CE glidein may run: its SciToken,
// which is not renewed, has to cover them and the queue allowance
// (annex.QueueWaitSeconds) within HTTP_API_JOB_IDTOKEN_MAX_LIFETIME.
func (h *Handler) ceMaxHours() int {
	left := int64(h.jobIDTokenMaxLifetimeOrDefault()/time.Second) - annex.QueueWaitSeconds
	return max(0, min(annex.MaxHours, int(left/3600)))
}

// ceLifetimeRefusal refuses a CE launch of hours its token cannot
// cover with the queue allowance, or nil.
func (h *Handler) ceLifetimeRefusal(hours int) *annexError {
	most := h.ceMaxHours()
	if hours <= most {
		return nil
	}
	ask := fmt.Sprintf("ask for at most %d hours", most)
	if most == 0 {
		ask = "no CE launch fits in it"
	}
	return annexRefusal(http.StatusBadRequest,
		"A glidein on an HTCondor-CE of %d hours needs a SciToken valid for %d seconds, its hours and %d hours "+
			"in the CE's queue, which is not renewed; this access point's limit is %d seconds (%s): %s",
		hours, int64(hours)*3600+annex.QueueWaitSeconds, annex.QueueWaitSeconds/3600,
		int64(h.jobIDTokenMaxLifetimeOrDefault()/time.Second), knobs.JobIDTokenMaxLifetime.Name(), ask)
}

// ceLaunchRefusal refuses a launch on a CE whose SciToken, which is not
// renewed, cannot outlast the glidein's queue allowance and hours; nil
// for any other launch.
func (h *Handler) ceLaunchRefusal(t *annexTarget, req AnnexLaunchRequest) *annexError {
	if t.ce == nil || req.Indefinite {
		return nil
	}
	hours := req.Hours
	if hours == 0 {
		// As launchDuration chooses: the default, within the queue's hours.
		hours = min(annex.DefaultHours, h.ceMaxHours())
	}
	return h.ceLifetimeRefusal(hours)
}

// ceTitle is the label of the CE named name, or name.
func (h *Handler) ceTitle(name string) string {
	for _, ce := range h.annexCEs {
		if ce.Name == name {
			return ce.Label
		}
	}
	return name
}

// ceToken is a SciToken for the job's owner at ce, for lifetime: what
// the gridmanager presents to the CE's schedd.
type ceToken struct {
	ExpiresAt time.Time
	JTI       string
	// token is the credential. It is written to the tar and nowhere else.
	token string
}

func (t *ceToken) tarEntry() spoolTarEntry {
	return spoolTarEntry{Name: annex.CETokenFile, Mode: 0o600, Content: []byte(t.token)}
}

// newCEJTI is a token's jti: short, and unique enough to tell two
// tokens apart in the logs.
func newCEJTI() (string, error) {
	b := make([]byte, 9)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// mintCEToken signs a WLCG-profile SciToken for owner at ce with the
// identity provider's key, and records that it did: who, which job,
// which CE, until when, and the jti. Never the token.
func (h *Handler) mintCEToken(ce annex.CE, owner, jobID string, lifetime time.Duration) (*ceToken, error) {
	issuer, refusal := h.ceIssuer()
	if refusal != nil {
		return nil, refusal
	}
	jti, err := newCEJTI()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	exp := now.Add(lifetime)
	scope := strings.Join(annex.CEScopes, " ")
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":      issuer,
		"sub":      owner,
		"aud":      ce.Audience,
		"scope":    scope,
		"wlcg.ver": "1.0",
		"iat":      now.Unix(),
		"nbf":      now.Unix(),
		"exp":      exp.Unix(),
		"jti":      jti,
	})
	tok.Header["kid"] = idpKeyID
	signed, err := tok.SignedString(h.idpProvider.privateKey)
	if err != nil {
		return nil, fmt.Errorf("failed to sign a SciToken for %s", owner)
	}
	h.logger.Info(logging.DestinationSecurity, "Minted a SciToken for an HTCondor-CE into a glidein's input sandbox",
		"user", owner, "job_id", jobID, "ce", ce.Name, "audience", ce.Audience, "scope", scope,
		"lifetime_seconds", int64(lifetime/time.Second), "expires_at", exp.UTC().Format(time.RFC3339), "jti", jti)
	e := audit.NewAppEvent(audit.AppTokenIssued, owner)
	e.Outcome = audit.OutcomeSuccess
	e.Target = owner
	e.Subject = jobID
	e.Details = map[string]any{
		"Kind":     "annex_ce_scitoken",
		"File":     annex.CETokenFile,
		"CE":       ce.Name,
		"Audience": ce.Audience,
		"Scopes":   slices.Clone(annex.CEScopes),
		"Expires":  exp.Unix(),
		"Jti":      jti,
	}
	h.recordApp(context.Background(), e)
	return &ceToken{ExpiresAt: time.Unix(exp.Unix(), 0), JTI: jti, token: signed}, nil
}
