package htcondor

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/htcondor/cedar/commands"

	"github.com/htcondor/golang-htcondor/config"
)

func revocationTestConfig(t *testing.T, text string) *config.Config {
	t.Helper()
	cfg, err := config.NewFromReader(strings.NewReader(text))
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return cfg
}

func TestServerSecurityConfigTokenRevocation(t *testing.T) {
	const methods = "SEC_DEFAULT_AUTHENTICATION_METHODS = IDTOKENS\n"
	alice := map[string]any{"sub": "alice@pool.example", "jti": "c760c2af193a1fd4e40bc9c53c96ee7c", "iss": "pool.example"}
	bob := map[string]any{"sub": "bob@pool.example", "jti": "51589392268b676ef68fc31af00e5a2f", "iss": "pool.example"}
	tests := []struct {
		name         string
		config       string
		alice, bobRv bool
	}{
		{"unset", "", false, false},
		{"by jti", `SEC_TOKEN_REVOCATION_EXPR = jti =?= "c760c2af193a1fd4e40bc9c53c96ee7c"`, true, false},
		{"by sub", `SEC_TOKEN_REVOCATION_EXPR = sub =?= "bob@pool.example"`, false, true},
		{"OSPool form", `SEC_TOKEN_REVOCATION_EXPR = (jti =?= "51589392268b676ef68fc31af00e5a2f") || (jti =?= "0000")`, false, true},
		{"macro expanded", "REVOKED_JTI = c760c2af193a1fd4e40bc9c53c96ee7c\nSEC_TOKEN_REVOCATION_EXPR = jti =?= \"$(REVOKED_JTI)\"", true, false},
		{"undefined revokes", `SEC_TOKEN_REVOCATION_EXPR = kid == "POOL"`, true, true},
		{"old name", `SEC_TOKEN_BLACKLIST_EXPR = sub =?= "alice@pool.example"`, true, false},
		{"new name wins", "SEC_TOKEN_REVOCATION_EXPR = sub =?= \"bob@pool.example\"\nSEC_TOKEN_BLACKLIST_EXPR = sub =?= \"alice@pool.example\"", false, true},
		{"empty new name falls back", "SEC_TOKEN_REVOCATION_EXPR =\nSEC_TOKEN_BLACKLIST_EXPR = sub =?= \"alice@pool.example\"", true, false},
		{"does not parse: revokes nothing", `SEC_TOKEN_REVOCATION_EXPR = jti =?= (`, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sc, err := GetServerSecurityConfig(revocationTestConfig(t, methods+tc.config+"\n"), commands.DC_NOP, "DEFAULT")
			if err != nil {
				t.Fatal(err)
			}
			if sc.TokenRevoked == nil {
				t.Fatal("server config has no TokenRevoked")
			}
			if got := sc.TokenRevoked(alice); got != tc.alice {
				t.Errorf("alice revoked = %v, want %v", got, tc.alice)
			}
			if got := sc.TokenRevoked(bob); got != tc.bobRv {
				t.Errorf("bob revoked = %v, want %v", got, tc.bobRv)
			}
		})
	}
}

// TestTokenRevocationCheckReadsCurrentConfig: the check reads the setting
// from the config it is handed at each token, so a reconfigure that swaps the
// config applies to a check made before it.
func TestTokenRevocationCheckReadsCurrentConfig(t *testing.T) {
	var cur atomic.Pointer[config.Config]
	cur.Store(revocationTestConfig(t, ""))
	check := TokenRevocationCheck(cur.Load)
	claims := map[string]any{"sub": "alice@pool.example", "jti": "j1"}

	if check(claims) {
		t.Fatal("revoked with no expression")
	}
	cur.Store(revocationTestConfig(t, `SEC_TOKEN_REVOCATION_EXPR = jti =?= "j1"`+"\n"))
	if !check(claims) {
		t.Fatal("not revoked after the expression was set")
	}
	cur.Store(revocationTestConfig(t, `SEC_TOKEN_REVOCATION_EXPR = jti =?= "j2"`+"\n"))
	if check(claims) {
		t.Fatal("still revoked after the expression changed")
	}
	cur.Store(nil)
	if check(claims) {
		t.Fatal("revoked with no config")
	}
}
