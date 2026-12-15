package appjob

import (
	"errors"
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
