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

package siteapps

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// Policy an administrator set through the web interface.
//
// The configuration remains the authority. This exists because an
// access point is not always provisioned by configuration management,
// and because the person who should decide whether a lab's app is
// published is not always the person with root on the access point.

// Upload is one administrator-published app.
type Upload struct {
	AppID       string
	Groups      []string
	Home        bool
	Enabled     bool
	Name        string
	Description string
	Icon        string
	UploadedBy  string
	UploadedAt  time.Time
	Digest      string
	SizeBytes   int64

	// SourceRepo, SourceRef and SourceAsset are where the bundle came
	// from, for one the server fetched rather than one handed over as
	// bytes. Empty for an uploaded file: nothing about it says where
	// it was built.
	//
	// SourceRef is the tag that was resolved, never the word
	// "latest" -- a row saying "latest" would compare equal to every
	// future release, and the update check would never fire.
	SourceRepo  string
	SourceRef   string
	SourceAsset string

	// Settings are the values of the app's declared settings, by name.
	// Names the bundle does not declare may be stored -- a newer
	// bundle may have dropped one -- but are never read.
	Settings map[string]string
}

// encodeSettings renders stored settings for the settings column.
func encodeSettings(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	b, err := json.Marshal(m)
	if err != nil {
		// Unreachable for map[string]string.
		return ""
	}
	return string(b)
}

// decodeSettings reads the settings column. A value that does not
// parse reads as no settings: the app still publishes, unconfigured,
// rather than being withdrawn over a column it can live without.
func decodeSettings(raw string) map[string]string {
	if raw == "" {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil
	}
	return m
}

// DBPolicy reads policy from the uploads table.
//
// The table is small -- one row per uploaded app -- and read on every
// rescan, so it is kept in memory and refreshed by Refresh rather than
// queried per lookup. Policy lookups happen inside a scan that is
// already holding the library's lock; going to the database there would
// put a query on that path for every bundle in the directory.
type DBPolicy struct {
	db   *sql.DB
	snap atomic.Pointer[map[string]Policy]
}

// NewDBPolicy returns a source over db, or nil when db is nil.
func NewDBPolicy(db *sql.DB) *DBPolicy {
	if db == nil {
		return nil
	}
	p := &DBPolicy{db: db}
	empty := map[string]Policy{}
	p.snap.Store(&empty)
	return p
}

// Refresh re-reads the table. Called before a scan.
//
// On failure the previous snapshot is kept and the error returned: an
// unreadable database must not silently withdraw every uploaded app,
// which would take a lab's interface down over a transient fault.
func (p *DBPolicy) Refresh(ctx context.Context) error {
	if p == nil || p.db == nil {
		return nil
	}
	rows, err := p.db.QueryContext(ctx, `
		SELECT app_id, app_groups, home, enabled, name, description, icon, settings
		  FROM site_app_uploads`)
	if err != nil {
		return fmt.Errorf("site app uploads: %w", err)
	}
	defer func() { _ = rows.Close() }()

	next := map[string]Policy{}
	for rows.Next() {
		var (
			id, groups, name, desc, icon, settings string
			home, enabled                          int
		)
		if err := rows.Scan(&id, &groups, &home, &enabled, &name, &desc, &icon, &settings); err != nil {
			return fmt.Errorf("site app uploads: %w", err)
		}
		h, e := home != 0, enabled != 0
		next[id] = Policy{
			Groups:      ParseGroupList(groups),
			Home:        &h,
			Enabled:     &e,
			Name:        name,
			Description: desc,
			Icon:        icon,
			Origin:      OriginUpload,
			Settings:    SettingMap(decodeSettings(settings)),
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("site app uploads: %w", err)
	}
	p.snap.Store(&next)
	return nil
}

// OriginUpload marks a policy an administrator set through the web
// interface, as against one read from the configuration.
const OriginUpload = "uploaded through the web interface"

// Policy implements PolicySource.
func (p *DBPolicy) Policy(id string) (Policy, bool) {
	if p == nil {
		return Policy{}, false
	}
	m := p.snap.Load()
	if m == nil {
		return Policy{}, false
	}
	pol, ok := (*m)[id]
	if !ok || len(pol.Groups) == 0 {
		return Policy{}, false
	}
	return pol, true
}

// DeclaredIDs implements PolicySource, in the macro spelling the
// loader compares against so that a chained source's answers are
// comparable with the configuration's.
func (p *DBPolicy) DeclaredIDs() []string {
	if p == nil {
		return nil
	}
	m := p.snap.Load()
	if m == nil {
		return nil
	}
	out := make([]string, 0, len(*m))
	for id, pol := range *m {
		if len(pol.Groups) > 0 {
			out = append(out, MacroID(id))
		}
	}
	sort.Strings(out)
	return out
}

// KnownIDs lists every uploaded app, as macro ids, whatever its
// groups.
func (p *DBPolicy) KnownIDs() []string {
	if p == nil {
		return nil
	}
	m := p.snap.Load()
	if m == nil {
		return nil
	}
	out := make([]string, 0, len(*m))
	for id := range *m {
		out = append(out, MacroID(id))
	}
	sort.Strings(out)
	return out
}

// Chain is several policy sources consulted in order: the first that
// declares an app decides it, entirely.
//
// The order is the precedence, and the only order used puts the
// configuration first. An uploaded policy for an id the configuration
// names is not merged with it and does not override it -- it is not
// consulted at all. Merging would mean an administrator could widen
// the groups on an app the operator had scoped, which is exactly what
// keeping policy in the configuration is for; and the upload path
// refuses such an id outright so that the situation is reported rather
// than silently ignored here.
type Chain []PolicySource

// Policy implements PolicySource.
func (c Chain) Policy(id string) (Policy, bool) {
	for _, s := range c {
		if s == nil {
			continue
		}
		if p, ok := s.Policy(id); ok {
			return p, true
		}
	}
	return Policy{}, false
}

// Refresh re-reads every member that has something to re-read.
//
// Without this the loader's refresh hook finds a Chain, which has no
// Refresh of its own, and the database-backed member inside it is
// never read: uploads would be accepted, written and recorded, and
// then never published, with nothing in the log to say why. The hook
// looks at the source it was given, and in every real deployment that
// source is this type.
func (c Chain) Refresh(ctx context.Context) error {
	var firstErr error
	for _, s := range c {
		r, ok := s.(interface{ Refresh(context.Context) error })
		if !ok {
			continue
		}
		if err := r.Refresh(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// KnownIDs is the union of what each member knows of.
func (c Chain) KnownIDs() []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range c {
		if s == nil {
			continue
		}
		for _, id := range knownIDs(s) {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	sort.Strings(out)
	return out
}

// DeclaredIDs implements PolicySource: the union, deduplicated.
func (c Chain) DeclaredIDs() []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range c {
		if s == nil {
			continue
		}
		for _, id := range s.DeclaredIDs() {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	sort.Strings(out)
	return out
}

// UploadStore reads and writes administrator-published apps.
type UploadStore struct{ db *sql.DB }

// NewUploadStore returns a store over db, or nil when db is nil.
func NewUploadStore(db *sql.DB) *UploadStore {
	if db == nil {
		return nil
	}
	return &UploadStore{db: db}
}

// Put records an uploaded app's policy, replacing any previous one.
//
// The settings column is written only for a new row. An existing app
// keeps the settings it has: a new bundle does not carry them, and
// writing the column here would undo a settings change made while the
// bundle was being uploaded.
func (s *UploadStore) Put(ctx context.Context, u Upload) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("no database is configured to record uploaded apps")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO site_app_uploads
			(app_id, app_groups, home, enabled, name, description, icon,
			 uploaded_by, uploaded_at, digest, size_bytes,
			 source_repo, source_ref, source_asset, settings)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(app_id) DO UPDATE SET
			app_groups=excluded.app_groups, home=excluded.home, enabled=excluded.enabled,
			name=excluded.name, description=excluded.description, icon=excluded.icon,
			uploaded_by=excluded.uploaded_by, uploaded_at=excluded.uploaded_at,
			digest=excluded.digest, size_bytes=excluded.size_bytes,
			source_repo=excluded.source_repo, source_ref=excluded.source_ref,
			source_asset=excluded.source_asset`,
		u.AppID, FormatGroupList(u.Groups), boolToInt(u.Home), boolToInt(u.Enabled),
		u.Name, u.Description, u.Icon, u.UploadedBy, u.UploadedAt.Unix(), u.Digest, u.SizeBytes,
		u.SourceRepo, u.SourceRef, u.SourceAsset, encodeSettings(u.Settings))
	if err != nil {
		return fmt.Errorf("record uploaded app %q: %w", u.AppID, err)
	}
	return nil
}

// PolicyChange is a change to an uploaded app's policy. A nil field is
// left as it is.
type PolicyChange struct {
	Groups      []string
	Home        *bool
	Name        *string
	Description *string
	Icon        *string
	// Settings sets each named setting to its value; a nil value
	// unsets it. Settings not named are left as they are.
	Settings map[string]*string
}

// Update applies a change to an uploaded app's policy, in one
// statement, touching only the columns -- and the settings -- it names.
// Nothing it does not name can be reverted by it, whatever else is
// written concurrently. Reports false, and writes nothing, when there
// is no row for the app.
func (s *UploadStore) Update(ctx context.Context, id string, c PolicyChange) (bool, error) {
	if s == nil || s.db == nil {
		return false, fmt.Errorf("no database is configured to record uploaded apps")
	}
	var (
		sets []string
		args []any
	)
	if c.Groups != nil {
		sets, args = append(sets, "app_groups = ?"), append(args, FormatGroupList(c.Groups))
	}
	if c.Home != nil {
		sets, args = append(sets, "home = ?"), append(args, boolToInt(*c.Home))
	}
	if c.Name != nil {
		sets, args = append(sets, "name = ?"), append(args, *c.Name)
	}
	if c.Description != nil {
		sets, args = append(sets, "description = ?"), append(args, *c.Description)
	}
	if c.Icon != nil {
		sets, args = append(sets, "icon = ?"), append(args, *c.Icon)
	}
	if len(c.Settings) > 0 {
		// A JSON merge patch: a null removes the key, so each setting
		// is changed in place rather than the whole object rewritten
		// from a copy read earlier.
		patch, err := json.Marshal(c.Settings)
		if err != nil {
			return false, fmt.Errorf("update uploaded app %q: %w", id, err)
		}
		sets = append(sets, "settings = json_patch("+
			"CASE WHEN json_valid(settings) THEN settings ELSE '{}' END, ?)")
		args = append(args, string(patch))
	}
	if len(sets) == 0 {
		_, found, err := s.Get(ctx, id)
		return found, err
	}
	args = append(args, id)
	//nolint:gosec // G202: the SET clauses are fixed strings chosen above; values are parameters.
	res, err := s.db.ExecContext(ctx, "UPDATE site_app_uploads SET "+strings.Join(sets, ", ")+
		" WHERE app_id = ?", args...)
	if err != nil {
		return false, fmt.Errorf("update uploaded app %q: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("update uploaded app %q: %w", id, err)
	}
	return n > 0, nil
}

// SetBundle records a new bundle for an app already uploaded, leaving
// its policy as it is. It writes UploadedBy, UploadedAt, Digest,
// SizeBytes and the three Source fields of u and nothing else, so a
// settings change made while a release was downloading is not undone.
// Reports false, and writes nothing, when there is no row for the app.
func (s *UploadStore) SetBundle(ctx context.Context, u Upload) (bool, error) {
	if s == nil || s.db == nil {
		return false, fmt.Errorf("no database is configured to record uploaded apps")
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE site_app_uploads SET
			uploaded_by = ?, uploaded_at = ?, digest = ?, size_bytes = ?,
			source_repo = ?, source_ref = ?, source_asset = ?
		 WHERE app_id = ?`,
		u.UploadedBy, u.UploadedAt.Unix(), u.Digest, u.SizeBytes,
		u.SourceRepo, u.SourceRef, u.SourceAsset, u.AppID)
	if err != nil {
		return false, fmt.Errorf("record bundle of uploaded app %q: %w", u.AppID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("record bundle of uploaded app %q: %w", u.AppID, err)
	}
	return n > 0, nil
}

// Get returns one uploaded app's record, and whether there is one.
//
// A row apiece rather than List plus a scan by the caller: the config
// editor reads one app, and the settings it does not change have to be
// carried across from the row that is already there.
func (s *UploadStore) Get(ctx context.Context, id string) (Upload, bool, error) {
	if s == nil || s.db == nil {
		return Upload{}, false, nil
	}
	var (
		u                Upload
		groups, settings string
		home, enabled    int
		at               int64
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT app_id, app_groups, home, enabled, name, description, icon,
		       uploaded_by, uploaded_at, digest, size_bytes,
		       source_repo, source_ref, source_asset, settings
		  FROM site_app_uploads WHERE app_id = ?`, id).
		Scan(&u.AppID, &groups, &home, &enabled, &u.Name, &u.Description, &u.Icon,
			&u.UploadedBy, &at, &u.Digest, &u.SizeBytes,
			&u.SourceRepo, &u.SourceRef, &u.SourceAsset, &settings)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Upload{}, false, nil
	case err != nil:
		return Upload{}, false, fmt.Errorf("read uploaded app %q: %w", id, err)
	}
	u.Groups, u.Home, u.Enabled, u.UploadedAt = ParseGroupList(groups), home != 0, enabled != 0, time.Unix(at, 0)
	u.Settings = decodeSettings(settings)
	return u, true, nil
}

// Delete forgets an uploaded app's policy. It does not remove the
// bundle; the caller does that, and does it second, so a failure
// leaves a bundle nothing publishes rather than a published bundle
// nobody has a record of.
func (s *UploadStore) Delete(ctx context.Context, id string) error {
	if s == nil || s.db == nil {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM site_app_uploads WHERE app_id = ?`, id); err != nil {
		return fmt.Errorf("forget uploaded app %q: %w", id, err)
	}
	return nil
}

// List returns every uploaded app, by id.
func (s *UploadStore) List(ctx context.Context) ([]Upload, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT app_id, app_groups, home, enabled, name, description, icon,
		       uploaded_by, uploaded_at, digest, size_bytes,
		       source_repo, source_ref, source_asset, settings
		  FROM site_app_uploads ORDER BY app_id`)
	if err != nil {
		return nil, fmt.Errorf("list uploaded apps: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Upload
	for rows.Next() {
		var (
			u                Upload
			groups, settings string
			home, enabled    int
			at               int64
		)
		if err := rows.Scan(&u.AppID, &groups, &home, &enabled, &u.Name, &u.Description, &u.Icon,
			&u.UploadedBy, &at, &u.Digest, &u.SizeBytes,
			&u.SourceRepo, &u.SourceRef, &u.SourceAsset, &settings); err != nil {
			return nil, fmt.Errorf("list uploaded apps: %w", err)
		}
		u.Groups, u.Home, u.Enabled, u.UploadedAt = ParseGroupList(groups), home != 0, enabled != 0, time.Unix(at, 0)
		u.Settings = decodeSettings(settings)
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list uploaded apps: %w", err)
	}
	return out, nil
}
