package docsmeta

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The command-line examples are meant to be pasted. These tests hold
// the tree to what that needs: a token never on a command line, and in
// the user guide, every page defining the shell variables it uses with
// the same block, before it uses them.

// fencedBlocks returns each fenced code block's content, in order.
func fencedBlocks(body string) []string {
	var blocks []string
	var cur []string
	in := false
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			if in {
				blocks = append(blocks, strings.Join(cur, "\n"))
				cur = nil
			}
			in = !in
			continue
		}
		if in {
			cur = append(cur, line)
		}
	}
	return blocks
}

// tokenOnArgv matches a credential written into a command's arguments:
// a literal Authorization header, or a variable that expands to one.
var tokenOnArgv = regexp.MustCompile(`-H\s+["']Authorization:|-H\s+"\$AUTH"|--oauth2-bearer`)

func TestTreeKeepsTokensOffCommandLines(t *testing.T) {
	for _, p := range loadTree(t) {
		body, err := bodyOf(filepath.Join(docsRoot, p.Path))
		if err != nil {
			t.Fatal(err)
		}
		for _, block := range fencedBlocks(string(body)) {
			for _, line := range strings.Split(block, "\n") {
				if tokenOnArgv.MatchString(line) {
					t.Errorf("%s: a token on the command line is readable with ps:\n\t%s\n"+
						"send the header as -H @<(printf 'Authorization: Bearer %%s\\n' \"$TOKEN\"), or use apcurl",
						p.Path, strings.TrimSpace(line))
				}
			}
		}
	}
}

// canonicalBlock is the first fenced block in page that contains marker.
func canonicalBlock(t *testing.T, page, marker string) string {
	t.Helper()
	body, err := bodyOf(filepath.Join(docsRoot, page))
	if err != nil {
		t.Fatal(err)
	}
	for _, block := range fencedBlocks(string(body)) {
		if strings.Contains(block, marker) {
			return block
		}
	}
	t.Fatalf("%s has no block containing %q", page, marker)
	return ""
}

var (
	usesAPI     = regexp.MustCompile(`\bapcurl\b|\$AP\b|\$\{AP\b`)
	usesGateway = regexp.MustCompile(`\$GATEWAY\b|\$\{GATEWAY\b`)
)

func TestTreeUserPagesDefineTheirShellVariables(t *testing.T) {
	setup := canonicalBlock(t, "user/tokens.md", "apcurl() {")
	gateway := canonicalBlock(t, "user/ssh.md", "export GATEWAY=")

	checked := 0
	for _, p := range loadTree(t) {
		if p.Audience != User {
			continue
		}
		body, err := bodyOf(filepath.Join(docsRoot, p.Path))
		if err != nil {
			t.Fatal(err)
		}
		blocks := fencedBlocks(string(body))
		// The first block to use a variable has to be the block that
		// defines it, so a reader who starts on this page has it, and
		// it has to be the same block on every page, so pasting it a
		// second time changes nothing.
		for _, want := range []struct {
			name  string
			uses  *regexp.Regexp
			block string
		}{
			{"$AP and apcurl", usesAPI, setup},
			{"$GATEWAY", usesGateway, gateway},
		} {
			for _, block := range blocks {
				if !want.uses.MatchString(block) {
					continue
				}
				checked++
				if block != want.block {
					t.Errorf("%s: the first block using %s is not the shared one that defines it:\n%s",
						p.Path, want.name, block)
				}
				break
			}
		}
	}
	if checked == 0 {
		t.Fatal("no user page uses $AP, apcurl or $GATEWAY; the test is looking at nothing")
	}
}
