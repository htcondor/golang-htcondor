package shareurl

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func testSigner(t *testing.T) *Signer {
	t.Helper()
	s, err := NewSigner([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	return s
}

func TestSignVerifyRoundTrip(t *testing.T) {
	s := testSigner(t)
	want := Payload{Cluster: 12, Proc: 3, Owner: "alice", Exp: time.Now().Add(time.Hour).Unix(), Kind: KindInput,
		Authz: []string{"READ", "WRITE"}}
	tok, err := s.Sign(want)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	got, err := s.Verify(tok, KindInput)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("round trip changed the payload: got %+v want %+v", *got, want)
	}
}

// An upload token must not be redeemable as a download, or possession of
// one silently grants the other.
func TestVerifyRejectsTheOtherKind(t *testing.T) {
	s := testSigner(t)
	exp := time.Now().Add(time.Hour).Unix()

	input, err := s.Sign(Payload{Cluster: 1, Proc: 0, Owner: "alice", Exp: exp, Kind: KindInput})
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if _, err := s.Verify(input, KindOutput); err == nil {
		t.Fatal("an input token verified as an output token")
	}

	output, err := s.Sign(Payload{Cluster: 1, Proc: 0, Owner: "alice", Exp: exp, Kind: KindOutput})
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if _, err := s.Verify(output, KindInput); err == nil {
		t.Fatal("an output token verified as an input token")
	}
	// ...and each still verifies as itself, so the check above is not
	// just rejecting everything.
	if _, err := s.Verify(output, KindOutput); err != nil {
		t.Fatalf("output token rejected as its own kind: %v", err)
	}
}

// Tokens minted before Kind existed carry no "k" field and are output
// tokens. Kind's zero value has to keep meaning that.
func TestLegacyPayloadWithoutKindIsAnOutputToken(t *testing.T) {
	s := testSigner(t)
	tok, err := s.Sign(Payload{Cluster: 7, Proc: 1, Owner: "bob", Exp: time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if _, err := s.Verify(tok, KindOutput); err != nil {
		t.Fatalf("a token minted with no Kind did not verify as an output token: %v", err)
	}
}

func TestVerifyRejectsTamperedAndExpired(t *testing.T) {
	s := testSigner(t)
	tok, err := s.Sign(Payload{Cluster: 1, Proc: 0, Owner: "alice",
		Exp: time.Now().Add(time.Hour).Unix(), Kind: KindInput})
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	// Flip a byte of the payload; the signature must stop matching.
	bad := []byte(tok)
	bad[0] ^= 0x01
	if _, err := s.Verify(string(bad), KindInput); err == nil {
		t.Fatal("a tampered token verified")
	}

	// A different key must not verify this token.
	other, err := NewSigner([]byte("ffffffffffffffffffffffffffffffff"))
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	if _, err := other.Verify(tok, KindInput); err == nil {
		t.Fatal("a token verified under the wrong key")
	}

	expired, err := s.Sign(Payload{Cluster: 1, Proc: 0, Owner: "alice",
		Exp: time.Now().Add(-time.Second).Unix(), Kind: KindInput})
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if _, err := s.Verify(expired, KindInput); err == nil {
		t.Fatal("an expired token verified")
	}
}

func TestVerifyRejectsAnOwnerlessToken(t *testing.T) {
	s := testSigner(t)
	tok, err := s.Sign(Payload{Cluster: 1, Proc: 0, Exp: time.Now().Add(time.Hour).Unix(), Kind: KindInput})
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if _, err := s.Verify(tok, KindInput); err == nil {
		t.Fatal("a token naming no owner verified; it would be redeemed as nobody")
	}
}

// The whole point of deriving from the signing key: two processes that
// read the same key agree, so a URL minted by the MCP server verifies in
// the REST daemon, and a restart does not strand outstanding URLs.
func TestKeyFromSigningKeyFileIsDeterministicAndDistinct(t *testing.T) {
	dir := t.TempDir()
	keyA := filepath.Join(dir, "POOL")
	if err := os.WriteFile(keyA, []byte("a pool signing key"), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	keyB := filepath.Join(dir, "OTHER")
	if err := os.WriteFile(keyB, []byte("a different key"), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}

	first, err := KeyFromSigningKeyFile(keyA)
	if err != nil {
		t.Fatalf("KeyFromSigningKeyFile: %v", err)
	}
	second, err := KeyFromSigningKeyFile(keyA)
	if err != nil {
		t.Fatalf("KeyFromSigningKeyFile (again): %v", err)
	}
	if string(first) != string(second) {
		t.Fatal("the same signing key produced two different share keys")
	}
	if len(first) != 32 {
		t.Fatalf("expected a 32-byte key, got %d", len(first))
	}

	other, err := KeyFromSigningKeyFile(keyB)
	if err != nil {
		t.Fatalf("KeyFromSigningKeyFile: %v", err)
	}
	if string(first) == string(other) {
		t.Fatal("two different signing keys produced the same share key")
	}

	// A token minted under one derivation verifies under the other, which
	// is the cross-process property stated above.
	minter, err := NewSigner(first)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	redeemer, err := NewSigner(second)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	tok, err := minter.Sign(Payload{Cluster: 5, Proc: 0, Owner: "alice",
		Exp: time.Now().Add(time.Hour).Unix(), Kind: KindInput})
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if _, err := redeemer.Verify(tok, KindInput); err != nil {
		t.Fatalf("a separately derived key could not verify the token: %v", err)
	}
}

func TestKeyFromSigningKeyFileRefusesNothingToDeriveFrom(t *testing.T) {
	if _, err := KeyFromSigningKeyFile(""); err == nil {
		t.Fatal("an unconfigured signing key path produced a key")
	}
	empty := filepath.Join(t.TempDir(), "POOL")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	if _, err := KeyFromSigningKeyFile(empty); err == nil {
		t.Fatal("an empty signing key file produced a key")
	}
}

func TestClampTTL(t *testing.T) {
	for _, tc := range []struct {
		name      string
		kind      Kind
		requested time.Duration
		want      time.Duration
	}{
		{"input default", KindInput, 0, DefaultInputTTL},
		{"input negative falls back to the default", KindInput, -time.Hour, DefaultInputTTL},
		{"input honored", KindInput, 2 * time.Hour, 2 * time.Hour},
		{"input capped", KindInput, 72 * time.Hour, MaxInputTTL},
		{"output default", KindOutput, 0, DefaultOutputTTL},
		{"output capped", KindOutput, 10 * time.Hour, MaxOutputTTL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClampTTL(tc.kind, tc.requested); got != tc.want {
				t.Fatalf("ClampTTL(%v, %v) = %v, want %v", tc.kind, tc.requested, got, tc.want)
			}
		})
	}
}

func TestNewSignerRejectsAWeakKey(t *testing.T) {
	if _, err := NewSigner(nil); err == nil {
		t.Fatal("an empty key was accepted")
	}
	if _, err := NewSigner([]byte("short")); err == nil {
		t.Fatal("a 5-byte key was accepted")
	}
}

// Each kind addresses its subject with a different field. A token
// missing the one its kind uses would be redeemed against a zero value
// -- watch "" or job 0.0 -- instead of being refused.
func TestVerifyRequiresASubjectForTheKind(t *testing.T) {
	s := testSigner(t)
	exp := time.Now().Add(time.Hour).Unix()

	noWatch, err := s.Sign(Payload{Owner: "alice", Exp: exp, Kind: KindWatch})
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if _, err := s.Verify(noWatch, KindWatch); err == nil {
		t.Fatal("a watch token naming no watch verified; it would poll watch \"\"")
	}

	jobWithWatch, err := s.Sign(Payload{
		Cluster: 1, Proc: 0, Owner: "alice", Exp: exp, Kind: KindInput, Watch: "w1",
	})
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if _, err := s.Verify(jobWithWatch, KindInput); err == nil {
		t.Fatal("a job token carrying a watch id verified; its subject is ambiguous")
	}

	good, err := s.Sign(Payload{Owner: "alice", Exp: exp, Kind: KindWatch, Watch: "w1"})
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	got, err := s.Verify(good, KindWatch)
	if err != nil {
		t.Fatalf("a well-formed watch token was refused: %v", err)
	}
	if got.Watch != "w1" {
		t.Fatalf("watch id round-tripped to %q", got.Watch)
	}
}

// A watch URL is held for the life of the question, so its lifetime
// tracks the watch's rather than a transfer's.
func TestWatchTTLsAreTheWatchLifetimes(t *testing.T) {
	defaultTTL, maxTTL := Defaults(KindWatch)
	if defaultTTL != DefaultWatchTTL || maxTTL != MaxWatchTTL {
		t.Fatalf("Defaults(KindWatch) = (%v, %v), want (%v, %v)",
			defaultTTL, maxTTL, DefaultWatchTTL, MaxWatchTTL)
	}
	if got := ClampTTL(KindWatch, 0); got != DefaultWatchTTL {
		t.Fatalf("default watch TTL = %v", got)
	}
	if got := ClampTTL(KindWatch, 30*24*time.Hour); got != MaxWatchTTL {
		t.Fatalf("an over-long watch TTL clamped to %v", got)
	}
}

// The access point is signed with the rest: re-aiming a URL at another
// AP's same-numbered job breaks the signature, and a token without one
// keeps the wire form it always had.
func TestScheddIsSigned(t *testing.T) {
	s := testSigner(t)
	p := Payload{Schedd: "ap2.example.org", Cluster: 1, Proc: 0, Owner: "alice",
		Exp: time.Now().Add(time.Hour).Unix(), Authz: []string{"READ", "WRITE"}}
	tok, err := s.Sign(p)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Verify(tok, KindOutput)
	if err != nil || got.Schedd != "ap2.example.org" {
		t.Fatalf("Verify = %+v, %v", got, err)
	}

	enc, sig, _ := strings.Cut(tok, ".")
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		t.Fatal(err)
	}
	moved := strings.Replace(string(raw), `"s":"ap2.example.org"`, `"s":"ap1.example.org"`, 1)
	if moved == string(raw) {
		t.Fatalf("payload does not carry s: %s", raw)
	}
	forged := base64.RawURLEncoding.EncodeToString([]byte(moved)) + "." + sig
	if _, err := s.Verify(forged, KindOutput); err == nil {
		t.Fatal("a URL re-aimed at another access point verified")
	}
	dropped := strings.Replace(string(raw), `"s":"ap2.example.org",`, "", 1)
	if _, err := s.Verify(base64.RawURLEncoding.EncodeToString([]byte(dropped))+"."+sig, KindOutput); err == nil {
		t.Fatal("a URL with its access point stripped verified")
	}

	// No schedd: no "s" member at all.
	p.Schedd = ""
	tok, err = s.Sign(p)
	if err != nil {
		t.Fatal(err)
	}
	enc, _, _ = strings.Cut(tok, ".")
	raw, _ = base64.RawURLEncoding.DecodeString(enc)
	if strings.Contains(string(raw), `"s"`) {
		t.Errorf("a single-AP token carries s: %s", raw)
	}
}

func dataPayload() Payload {
	return Payload{Owner: "alice@test.domain", Exp: time.Now().Add(time.Hour).Unix(), Kind: KindData,
		Source: "osdf", Path: "/pub/data/runs", Archive: "tar.gz"}
}

func TestDataTokenRoundTrip(t *testing.T) {
	s := testSigner(t)
	want := dataPayload()
	tok, err := s.Sign(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Verify(tok, KindData)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("round trip changed the payload: got %+v want %+v", *got, want)
	}
}

// A data token is not redeemable as any other kind, and no other kind
// is redeemable as one.
func TestDataTokenIsOnlyADataToken(t *testing.T) {
	s := testSigner(t)
	exp := time.Now().Add(time.Hour).Unix()
	data, err := s.Sign(dataPayload())
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []Kind{KindOutput, KindInput, KindWatch} {
		if _, err := s.Verify(data, k); err == nil {
			t.Errorf("a data token verified as kind %q", k)
		}
	}
	for _, p := range []Payload{
		{Cluster: 1, Owner: "alice", Exp: exp, Kind: KindOutput},
		{Cluster: 1, Owner: "alice", Exp: exp, Kind: KindInput},
		{Owner: "alice", Exp: exp, Kind: KindWatch, Watch: "w1"},
	} {
		tok, err := s.Sign(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Verify(tok, KindData); err == nil {
			t.Errorf("a %q token verified as a data token", p.Kind)
		}
	}
}

// A data token names a source and a path, and only a data token names
// either, or an archive format.
func TestDataTokenRequiresItsSubject(t *testing.T) {
	s := testSigner(t)
	exp := time.Now().Add(time.Hour).Unix()
	for name, c := range map[string]struct {
		p    Payload
		kind Kind
	}{
		"data without a source":     {Payload{Owner: "alice", Exp: exp, Kind: KindData, Path: "/pub/data/a.txt"}, KindData},
		"data without a path":       {Payload{Owner: "alice", Exp: exp, Kind: KindData, Source: "osdf"}, KindData},
		"output naming a source":    {Payload{Owner: "alice", Exp: exp, Source: "osdf"}, KindOutput},
		"output naming a path":      {Payload{Owner: "alice", Exp: exp, Path: "/pub/data/a.txt"}, KindOutput},
		"watch naming an archive":   {Payload{Owner: "alice", Exp: exp, Kind: KindWatch, Watch: "w1", Archive: "tar.gz"}, KindWatch},
		"input naming data subject": {Payload{Owner: "alice", Exp: exp, Kind: KindInput, Source: "osdf", Path: "/x"}, KindInput},
	} {
		tok, err := s.Sign(c.p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Verify(tok, c.kind); err == nil {
			t.Errorf("%s verified", name)
		}
	}
}

// Source, path and format are signed: changing any of them breaks the
// signature, and so does expiry.
func TestDataTokenIsTamperProof(t *testing.T) {
	s := testSigner(t)
	tok, err := s.Sign(dataPayload())
	if err != nil {
		t.Fatal(err)
	}
	enc, sig, _ := strings.Cut(tok, ".")
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		t.Fatal(err)
	}
	for _, swap := range [][2]string{
		{`"ds":"osdf"`, `"ds":"home"`},
		{`"dp":"/pub/data/runs"`, `"dp":"/pub"`},
		{`"df":"tar.gz"`, `"df":"zip"`},
		{`,"df":"tar.gz"`, ``},
		{`"o":"alice@test.domain"`, `"o":"bob@test.domain"`},
	} {
		changed := strings.Replace(string(raw), swap[0], swap[1], 1)
		if changed == string(raw) {
			t.Fatalf("payload does not carry %s: %s", swap[0], raw)
		}
		forged := base64.RawURLEncoding.EncodeToString([]byte(changed)) + "." + sig
		if _, err := s.Verify(forged, KindData); err == nil {
			t.Errorf("a token with %s changed to %s verified", swap[0], swap[1])
		}
	}

	expired := dataPayload()
	expired.Exp = time.Now().Add(-time.Second).Unix()
	tok, err = s.Sign(expired)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Verify(tok, KindData); err == nil {
		t.Fatal("an expired data token verified")
	}
}

// The data members are omitted from every other kind's token, so the
// wire form of those is unchanged.
func TestOtherKindsCarryNoDataMembers(t *testing.T) {
	s := testSigner(t)
	tok, err := s.Sign(Payload{Cluster: 1, Owner: "alice", Exp: time.Now().Add(time.Hour).Unix(),
		Authz: []string{"READ", "WRITE"}})
	if err != nil {
		t.Fatal(err)
	}
	enc, _, _ := strings.Cut(tok, ".")
	raw, _ := base64.RawURLEncoding.DecodeString(enc)
	for _, member := range []string{`"ds"`, `"dp"`, `"df"`} {
		if strings.Contains(string(raw), member) {
			t.Errorf("an output token carries %s: %s", member, raw)
		}
	}
}

func TestDataTTLs(t *testing.T) {
	if got := ClampTTL(KindData, 0); got != DefaultDataTTL {
		t.Fatalf("default data TTL = %v", got)
	}
	if got := ClampTTL(KindData, 24*time.Hour); got != MaxDataTTL {
		t.Fatalf("an over-long data TTL clamped to %v", got)
	}
	if NeededAuthz(KindData) != nil {
		t.Fatalf("a data token needs %v; it reaches no daemon", NeededAuthz(KindData))
	}
}

// A job-file token names its file, and nothing else does: without the
// file it would redeem as an empty path, and a file on another kind
// would mean nothing to its redeemer.
func TestJobFileTokenRequiresItsSubject(t *testing.T) {
	s := testSigner(t)
	exp := time.Now().Add(time.Hour).Unix()
	good := Payload{Cluster: 7, Owner: "alice", Exp: exp, Kind: KindJobFile, File: "shot.png",
		Authz: []string{"READ", "WRITE"}}
	tok, err := s.Sign(good)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Verify(tok, KindJobFile)
	if err != nil {
		t.Fatalf("a job-file token did not verify: %v", err)
	}
	if got.File != "shot.png" || got.Cluster != 7 {
		t.Fatalf("round trip lost the subject: %+v", got)
	}
	if _, err := s.Verify(tok, KindOutput); err == nil {
		t.Fatal("a job-file token redeemed as an output token")
	}
	typed := good
	typed.Type = "image/png"
	if tok, err = s.Sign(typed); err != nil {
		t.Fatal(err)
	}
	if got, err = s.Verify(tok, KindJobFile); err != nil || got.Type != "image/png" {
		t.Fatalf("a typed job-file token: %+v, %v", got, err)
	}

	bad := map[string]struct {
		p    Payload
		kind Kind
	}{
		"job file without a file": {Payload{Owner: "alice", Exp: exp, Kind: KindJobFile}, KindJobFile},
		"output with a file":      {Payload{Owner: "alice", Exp: exp, File: "x"}, KindOutput},
		"output with a type":      {Payload{Owner: "alice", Exp: exp, Type: "image/png"}, KindOutput},
	}
	for name, c := range bad {
		tok, err := s.Sign(c.p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Verify(tok, c.kind); err == nil {
			t.Errorf("%s: verified", name)
		}
	}
}

func TestJobFileTTLsAndAuthz(t *testing.T) {
	if got := ClampTTL(KindJobFile, 0); got != DefaultJobFileTTL {
		t.Fatalf("default job-file TTL = %v", got)
	}
	if got := ClampTTL(KindJobFile, 24*time.Hour); got != MaxJobFileTTL {
		t.Fatalf("an over-long job-file TTL clamped to %v", got)
	}
	// condor_ssh_to_job's GET_JOB_CONNECT_INFO is a WRITE command.
	if got := NeededAuthz(KindJobFile); !slices.Equal(got, []string{"READ", "WRITE"}) {
		t.Fatalf("a job-file token needs %v", got)
	}
}
