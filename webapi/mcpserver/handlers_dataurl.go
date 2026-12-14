package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/shareurl"
)

// create_data_download_url hands an agent a URL for an object, or a
// whole collection, in a data source. Without it, getting a file out of
// the OSDF means submitting a job to copy it into a sandbox and then
// downloading the sandbox; with it the agent's own shell fetches the
// bytes, which never pass through the conversation.

// dataArchiveFormat is the one archive format the tool mints: a tar.gz
// is listed as it is written, so it has no bound on what it holds, and
// unpacks from a pipe.
const dataArchiveFormat = "tar.gz"

// dataDownloadURLTool describes create_data_download_url.
func dataDownloadURLTool() Tool {
	return Tool{
		Name: "create_data_download_url",
		Description: "Create a short-lived URL that downloads an object, or everything under a collection, " +
			"from one of this access point's data sources (a Pelican federation such as the OSDF). " +
			"Use it to get data out of a data source without submitting a job to fetch it, and without " +
			"passing the bytes through this conversation. Find paths with list_data.\n\n" +
			"The URL needs no credentials -- possession of it is the authorization -- and reads as you, " +
			"with your own access to the source. Fetch it with a shell command:\n" +
			"  curl -fsSL '<url>' -o <file>               (one object)\n" +
			"  curl -fsSL '<url>' | tar xz -C ./<dir>     (archive=true: a tar.gz of the collection)\n" +
			"Do NOT read the content into your context. The URL can also be handed to the person you " +
			"are working for, to click.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"source": map[string]interface{}{
					"type":        "string",
					"description": "A data source's name, from list_data.",
				},
				"path": map[string]interface{}{
					"type": "string",
					"description": "What to download, under the source's root: a path such as an entry's path from list_data, " +
						"a path relative to the root, or a pelican:// or osdf:/// URL such as an entry's url.",
				},
				"archive": map[string]interface{}{
					"type": "boolean",
					"description": "false (the default) downloads path as one object; true downloads everything " +
						"under the collection at path as one tar.gz.",
				},
				"ttl_seconds": map[string]interface{}{
					"type": "integer",
					"description": fmt.Sprintf("How long the URL can be used to start a download, in seconds. "+
						"Default %d, maximum %d.",
						int(shareurl.DefaultDataTTL.Seconds()), int(shareurl.MaxDataTTL.Seconds())),
				},
			},
			"required": []string{"source", "path"},
		},
	}
}

// offersDataDownloadURL reports whether create_data_download_url
// belongs in the catalogue: there is data to download, and this server
// can mint a URL the REST API will redeem.
func (s *Server) offersDataDownloadURL() bool {
	return s.offersListData() && s.shareSigner != nil && strings.TrimSpace(s.httpBaseURL) != ""
}

func (s *Server) toolCreateDataDownloadURL(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	if !s.offersListData() {
		return nil, fmt.Errorf("this access point has no data sources configured (HTTP_API_DATA_SOURCES)")
	}
	if s.shareSigner == nil {
		return nil, fmt.Errorf("download URLs are unavailable: this server has no pool signing key configured " +
			"(set SEC_TOKEN_POOL_SIGNING_KEY_FILE, or HTTP_API_SIGNING_KEY)")
	}
	base := strings.TrimRight(strings.TrimSpace(s.httpBaseURL), "/")
	if base == "" {
		return nil, fmt.Errorf("download URLs are unavailable: this server does not know the REST API's " +
			"public address (set HTTP_API_BASE_URL)")
	}

	source := stringArg(args, "source")
	if source == "" {
		return nil, fmt.Errorf("source is required; call list_data without arguments to see the sources")
	}
	objectPath := stringArg(args, "path")
	if objectPath == "" {
		return nil, fmt.Errorf("path is required; call list_data with source %q to find one", source)
	}
	archive, _ := args["archive"].(bool)

	// The URL reads as whoever minted it, with their own grant of the
	// source's connector, so it names the caller exactly as the data
	// API knows them. A placementd account from outside UID_DOMAIN is
	// refused, as it is for the job share URLs: the redeem path has no
	// session to tell it apart from the local user of the same name.
	actor := htcondor.GetAuthenticatedUserFromContext(ctx)
	if actor == "" {
		return nil, fmt.Errorf("no authenticated user; a download URL reads as the user who asks for it")
	}
	if s.placementOutsideUIDDomain(ctx, actor) {
		return nil, errOutsideUIDDomain
	}

	// Checked now, as the caller, so a wrong path or a missing grant is
	// refused here with the reason rather than at download time as a
	// bare status.
	entry, err := s.data.Check(ctx, source, objectPath, archive)
	if err != nil {
		return nil, err
	}

	ttl := shareurl.ClampTTL(shareurl.KindData, ttlSecondsArg(args))
	exp := time.Now().Add(ttl)
	format := ""
	if archive {
		format = dataArchiveFormat
	}
	u, err := mintDataURL(s.shareSigner, base, source, entry.Path, format, actor, exp)
	if err != nil {
		return nil, err
	}

	var sb strings.Builder
	what := "the object " + entry.Path
	if archive {
		what = "a tar.gz of everything under " + entry.Path
	}
	fmt.Fprintf(&sb, "Download URL for %s in %s (valid until %s, reads as %s):\n\n%s\n\n",
		what, source, exp.Format(time.RFC3339), actor, u)
	sb.WriteString("Fetch it with a shell command rather than reading it in, for example:\n")
	if archive {
		fmt.Fprintf(&sb, "  curl -fsSL '%s' | tar xz -C ./data\n\n", u)
	} else {
		fmt.Fprintf(&sb, "  curl -fsSL '%s' -o %s\n\n", u, shellWord(entry.Name))
	}
	sb.WriteString("The URL needs no credentials, so it can be handed to whoever wants the data -- " +
		"including the person you are working for, to click. A download must start before the URL " +
		"expires, and it reads with your access to the source at that time.")

	structured := map[string]interface{}{
		"url":         u,
		"source":      source,
		"path":        entry.Path,
		"archive":     archive,
		"owner":       actor,
		"expires_at":  exp.Format(time.RFC3339),
		"ttl_seconds": int(ttl.Seconds()),
	}
	if archive {
		structured["format"] = format
	} else {
		structured["size"] = entry.Size
	}
	return structuredTextResult(sb.String(), structured), nil
}

// mintDataURL signs one data-share token and builds the URL that
// redeems it. The token carries everything the download is: source,
// path and format are inside the HMAC, and the URL's query holds
// nothing else for a holder to change.
func mintDataURL(
	signer *shareurl.Signer,
	base, source, objectPath, format, owner string,
	exp time.Time,
) (string, error) {
	tok, err := signer.Sign(shareurl.Payload{
		Owner:   owner,
		Exp:     exp.Unix(),
		Kind:    shareurl.KindData,
		Source:  source,
		Path:    objectPath,
		Archive: format,
	})
	if err != nil {
		return "", fmt.Errorf("failed to sign download URL: %w", err)
	}
	return fmt.Sprintf("%s/api/v1/share/data?t=%s", base, tok), nil
}

// shellWord quotes s as one word for a POSIX shell. An object's name is
// whatever its origin says it is, and it goes into a command line the
// agent may run as it stands.
func shellWord(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
