package htcondor

import (
	"context"
	"fmt"
	"net"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/message"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"
	"github.com/htcondor/golang-htcondor/internal/testnet"
)

func okReply(t *testing.T) *classad.ClassAd {
	t.Helper()
	return mustAd(t, map[string]any{"Result": 0, "NumAds": 1})
}

// isDeleteRef reports whether attr is the bare reference `delete`, which the
// schedd reads as "remove this attribute".
func isDeleteRef(ad *classad.ClassAd, attr string) bool {
	e, ok := ad.Lookup(attr)
	return ok && e.String() == "delete"
}

func TestCreateUserRecordWireFormat(t *testing.T) {
	f := newFakeUserRecSchedd(t, okReply(t))
	s := NewSchedd("test", f.addr)
	_, err := s.CreateUserRecord(placementTestContext(t), "alice@ap.example", false,
		UserRecordAttrs{"ScimExternalId": "comanage:1", "DisableReason": "review"})
	if err != nil {
		t.Fatalf("CreateUserRecord: %v", err)
	}
	if f.cmd != commands.ENABLE_USERREC || len(f.ads) != 1 {
		t.Fatalf("cmd=%d ads=%d", f.cmd, len(f.ads))
	}
	ad := f.ads[0]
	for attr, want := range map[string]string{"User": "alice@ap.example", "ScimExternalId": "comanage:1", "DisableReason": "review"} {
		if got, _ := ad.EvaluateAttrString(attr); got != want {
			t.Errorf("%s = %q, want %q", attr, got, want)
		}
	}
	if v, ok := ad.EvaluateAttrBool("_userrec_opt_create"); !ok || !v {
		t.Error("create option missing")
	}
	if v, ok := ad.EvaluateAttrBool("Enabled"); !ok || v {
		t.Errorf("Enabled = %v,%v; want false", v, ok)
	}
	if _, ok := ad.Lookup("TargetType"); ok {
		t.Error("an owner create carried TargetType")
	}
}

func TestCreateProjectRecordWireFormat(t *testing.T) {
	f := newFakeUserRecSchedd(t, okReply(t))
	s := NewSchedd("test", f.addr)
	if _, err := s.CreateProjectRecord(placementTestContext(t), "physics-lab", true, nil); err != nil {
		t.Fatalf("CreateProjectRecord: %v", err)
	}
	ad := f.ads[0]
	if got, _ := ad.EvaluateAttrString("TargetType"); got != "Project" {
		t.Errorf("TargetType = %q", got)
	}
	if got, _ := ad.EvaluateAttrString("Name"); got != "physics-lab" {
		t.Errorf("Name = %q", got)
	}
	if v, ok := ad.EvaluateAttrBool("_userrec_opt_create_project"); !ok || !v {
		t.Error("create_project option missing")
	}
	if _, ok := ad.Lookup("User"); ok {
		t.Error("a project create carried User")
	}
}

func TestUpdateUserRecordWireFormat(t *testing.T) {
	f := newFakeUserRecSchedd(t, okReply(t))
	s := NewSchedd("test", f.addr)
	enabled := true
	_, err := s.UpdateUserRecord(placementTestContext(t), UserRecordOwner, "alice@ap.example", &enabled,
		UserRecordAttrs{"ScimExternalId": nil, "ScimDeleted": nil})
	if err != nil {
		t.Fatalf("UpdateUserRecord: %v", err)
	}
	ad := f.ads[0]
	if f.cmd != commands.ENABLE_USERREC {
		t.Fatalf("cmd = %d", f.cmd)
	}
	if v, ok := ad.EvaluateAttrBool("_userrec_opt_update"); !ok || !v {
		t.Error("update option missing")
	}
	if v, ok := ad.EvaluateAttrBool("Enabled"); !ok || !v {
		t.Error("Enabled not sent")
	}
	for _, attr := range []string{"ScimExternalId", "ScimDeleted"} {
		if !isDeleteRef(ad, attr) {
			t.Errorf("%s not sent as delete", attr)
		}
	}

	// Without enabled, Enabled is not sent, so the record's state stays.
	f.ads = nil
	if _, err := s.UpdateUserRecord(placementTestContext(t), UserRecordOwner, "alice@ap.example", nil,
		UserRecordAttrs{"ScimExternalId": "x"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.ads[0].Lookup("Enabled"); ok {
		t.Error("Enabled sent without being asked for")
	}
}

func TestEditAndDeleteUserRecordWireFormat(t *testing.T) {
	f := newFakeUserRecSchedd(t, okReply(t))
	s := NewSchedd("test", f.addr)
	if _, err := s.EditUserRecord(placementTestContext(t), UserRecordOwner, "alice@ap.example",
		UserRecordAttrs{"ScimDeleted": true, "Count": 3}); err != nil {
		t.Fatalf("EditUserRecord: %v", err)
	}
	if f.cmd != commands.EDIT_USERREC {
		t.Fatalf("cmd = %d", f.cmd)
	}
	if v, ok := f.ads[0].EvaluateAttrBool("ScimDeleted"); !ok || !v {
		t.Error("ScimDeleted not sent")
	}
	if v, ok := f.ads[0].EvaluateAttrInt("Count"); !ok || v != 3 {
		t.Error("Count not sent")
	}

	f.ads = nil
	if _, err := s.DeleteUserRecord(placementTestContext(t), UserRecordProject, "lab", "gone"); err != nil {
		t.Fatalf("DeleteUserRecord: %v", err)
	}
	if f.cmd != commands.DELETE_USERREC {
		t.Fatalf("cmd = %d", f.cmd)
	}
	if got, _ := f.ads[0].EvaluateAttrString("DisableReason"); got != "gone" {
		t.Errorf("DisableReason = %q", got)
	}
}

// An attribute that would change what the command does, rather than what
// the record holds, is refused before dialing.
func TestUserRecordAttrsRefuseControlAttributes(t *testing.T) {
	s := NewSchedd("test", testnet.HangUpSinful(t))
	for _, attr := range []string{"User", "name", "TargetType", "Requirements", "Enabled", "_userrec_opt_create"} {
		if _, err := s.EditUserRecord(placementTestContext(t), UserRecordOwner, "a@b", UserRecordAttrs{attr: "x"}); err == nil {
			t.Errorf("attribute %s accepted", attr)
		}
	}
	if _, err := s.EditUserRecord(placementTestContext(t), UserRecordOwner, "a@b", nil); err == nil {
		t.Error("an edit with nothing to change was sent")
	}
	if _, err := s.EditUserRecord(placementTestContext(t), UserRecordOwner, "a@b", UserRecordAttrs{"X": 1.5}); err == nil {
		t.Error("an unsupported value type was accepted")
	}
}

// The schedd answers QUERY_USERREC_ADS with every matching ad and the
// summary in one CEDAR message (command_query_user_ads ends the message
// only after the summary). Reading each ad as a message of its own failed
// on the second read whenever any record matched.
func TestQueryUserRecordsReadsOneMessage(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // test-only loopback listener
	if err != nil {
		t.Fatal(err)
	}
	srv := cedarserver.New(&security.SecurityConfig{
		AuthMethods:    []security.AuthMethod{security.AuthFS},
		Authentication: security.SecurityRequired,
		CryptoMethods:  []security.CryptoMethod{security.CryptoAES},
		Encryption:     security.SecurityOptional,
		Integrity:      security.SecurityOptional,
		SessionCache:   security.NewSessionCache(),
	})
	srv.Handle(commands.QUERY_USERREC_ADS, func(ctx context.Context, c *cedarserver.Conn) error {
		if _, err := message.NewMessageFromStream(c.Stream).GetClassAd(ctx); err != nil {
			return err
		}
		out := message.NewMessageForStream(c.Stream)
		for _, ad := range []*classad.ClassAd{
			mustAd(t, map[string]any{"MyType": "Owner", "User": "alice@ap", "Enabled": 0}),
			mustAd(t, map[string]any{"MyType": "Owner", "User": "bob@ap"}),
			mustAd(t, map[string]any{"MyType": "Summary"}),
		} {
			if err := out.PutClassAd(ctx, ad); err != nil {
				return err
			}
		}
		return out.FinishMessage(ctx)
	}, "READ")
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx, ln) }()
	t.Cleanup(func() { cancel(); _ = ln.Close() })

	s := NewSchedd("test", fmt.Sprintf("<%s>", ln.Addr().String()))
	recs, err := s.QueryUserRecords(placementTestContext(t), &UserRecordQueryOptions{Constraint: "true"})
	if err != nil {
		t.Fatalf("QueryUserRecords: %v", err)
	}
	if len(recs) != 2 || recs[0].User != "alice@ap" || !recs[0].IsDisabled() || recs[1].User != "bob@ap" {
		t.Fatalf("records = %+v", recs)
	}
}
