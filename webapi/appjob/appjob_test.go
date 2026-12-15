package appjob

import (
	"errors"
	"strings"
	"testing"
)

func TestBuildSubmitFileRefusesAnImageThatEndsTheLine(t *testing.T) {
	base := Submit{Title: "test", SessionID: "s", Universe: "container", Executable: "launch.sh", BatchName: "b", AppValue: "v", LogBase: "app"}
	ok := base
	ok.Image = "docker://example/app:1"
	if _, err := BuildSubmitFile(ok); err != nil {
		t.Fatalf("a plain image was refused: %v", err)
	}
	for _, img := range []string{"x.sif\n+a = 1", "x.sif\r+a = 1", "a b", "x\ty", "x\x00y"} {
		bad := base
		bad.Image = img
		if _, err := BuildSubmitFile(bad); !errors.Is(err, ErrBadImage) {
			t.Errorf("image %q: got %v, want ErrBadImage", img, err)
		}
	}
}

// Only an app that serves VNC declares a socket for it.
func TestBuildSubmitFileDeclaresAVNCSocketOnlyWhenAsked(t *testing.T) {
	base := Submit{Title: "test", SessionID: "s", Image: "docker://example/app:1", Executable: "launch.sh", BatchName: "b", AppValue: "v", LogBase: "app"}
	out, err := BuildSubmitFile(base)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "VNCSocket") {
		t.Errorf("an app with no VNC socket declares one:\n%s", out)
	}
	base.VNCSocket = "desktop.sock"
	out, err = BuildSubmitFile(base)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `+VNCSocket = "desktop.sock"`+"\n") {
		t.Errorf("submit file lacks the VNCSocket line:\n%s", out)
	}
}
