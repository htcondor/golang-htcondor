package desktop

import (
	"errors"
	"strings"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/jobvnc"
)

func TestVMDisk(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"osdf:///chtc/staging/b/fleet-vm.qcow2", "fleet-vm.qcow2:vda:w:qcow2"},
		{"  pelican://osg-htc.org/ospool/ap40/data/u/desktop.img  ", "desktop.img:vda:w:raw"},
		{"https://example.org/images/Desktop_1.RAW", "Desktop_1.RAW:vda:w:raw"},
	} {
		got, err := VMDisk(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("VMDisk(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{
		"",
		"fleet-vm.qcow2",                      // not a URL
		"/staging/b/fleet-vm.qcow2",           // a path, not a URL
		"osdf:///a/fleet vm.qcow2",            // whitespace
		"osdf:///a/x.qcow2,osdf:///b/y.qcow2", // a list
		"https://example.org/x.qcow2?token=1", // a query names the file differently
		"https://example.org/",                // no file
		"osdf:///a/disk:1.qcow2",              // ':' splits vm_disk
		"osdf:///a/x.vmdk",                    // a format not offered
		"osdf:///a/ubuntu-iso-desktop.qcow2",  // attached as a CD-ROM
	} {
		if got, err := VMDisk(bad); err == nil {
			t.Errorf("VMDisk(%q) = %q, want it refused", bad, got)
		} else {
			var be *BadVMImageError
			if !errors.As(err, &be) {
				t.Errorf("VMDisk(%q): err %T, want *BadVMImageError", bad, err)
			}
		}
	}
}

func TestBuildVMSubmitFile(t *testing.T) {
	out, err := BuildVMSubmitFile(VMSubmitArgs{
		SessionID:         "s1",
		Image:             "osdf:///chtc/staging/b/fleet-vm.qcow2",
		Cpus:              2,
		MemoryMB:          4096,
		DiskMB:            20480,
		MaxLifetime:       time.Hour,
		ExtraRequirements: `TARGET.Arch == "X86_64"`,
		CallerSubmitLines: "+WantFoo = true",
		ExtraSubmitLines:  "accounting_group = interactive",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"universe = vm",
		"vm_type = kvm",
		"vm_disk = fleet-vm.qcow2:vda:w:qcow2",
		"vm_memory = 4096",
		"vm_vcpus = 2",
		"vm_vnc = true",
		"vm_no_output_vm = true",
		"transfer_input_files = osdf:///chtc/staging/b/fleet-vm.qcow2, " + VMSessionFile,
		`requirements = (TARGET.HasVM =?= True) && (TARGET.Arch == "X86_64")`,
		`+VNCSocket = "` + jobvnc.VMSocketName + `"`,
		`+HTCondorAPIApp = "desktop"`,
		"batch_name = " + BatchName("s1"),
		"periodic_remove = (time() - JobStartDate) > 3600",
		"log = desktop.log",
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("submit file lacks %q:\n%s", want, out)
		}
	}
	// VM universe refuses these outright.
	for _, refused := range []string{"output", "error", "container_image", "docker_override_entrypoint"} {
		if strings.Contains(out, "\n"+refused) {
			t.Errorf("submit file has %s, which VM universe does not take:\n%s", refused, out)
		}
	}
	if strings.Index(out, "accounting_group") < strings.Index(out, "+WantFoo") {
		t.Error("operator submit lines must come after the caller's")
	}

	// What the schedd would be sent.
	sf, err := htcondor.ParseSubmitFile(strings.NewReader(out))
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, out)
	}
	ad, err := sf.MakeJobAd(htcondor.JobID{Cluster: 19, Proc: 0}, nil)
	if err != nil {
		t.Fatalf("MakeJobAd: %v\n%s", err, out)
	}
	if u, _ := ad.EvaluateAttrInt("JobUniverse"); u != jobvnc.VMUniverse {
		t.Errorf("JobUniverse = %d, want %d", u, jobvnc.VMUniverse)
	}
	if v, ok := ad.EvaluateAttrBool(jobvnc.VMConsoleAttr); !ok || !v {
		t.Errorf("%s = %v (ok %v), want true", jobvnc.VMConsoleAttr, v, ok)
	}
	if v, _ := ad.EvaluateAttrString(jobvnc.Attr); v != jobvnc.VMSocketName {
		t.Errorf("%s = %q, want %q", jobvnc.Attr, v, jobvnc.VMSocketName)
	}
	if v, _ := ad.EvaluateAttrString("VMPARAM_vm_Disk"); v != "fleet-vm.qcow2:vda:w:qcow2" {
		t.Errorf("VMPARAM_vm_Disk = %q", v)
	}
	if v, _ := ad.EvaluateAttrInt("JobVMMemory"); v != 4096 {
		t.Errorf("JobVMMemory = %d", v)
	}
	if v, _ := ad.EvaluateAttrBool("VMPARAM_No_Output_VM"); !v {
		t.Error("VMPARAM_No_Output_VM is not true")
	}
	if v, _ := ad.EvaluateAttrString("TransferInput"); !strings.Contains(v, VMSessionFile) || !strings.Contains(v, "osdf://") {
		t.Errorf("TransferInput = %q, want the image and %s", v, VMSessionFile)
	}
	req, _ := ad.Lookup("Requirements")
	if req == nil || !strings.Contains(req.String(), "HasVM") {
		t.Errorf("Requirements = %v, want HasVM", req)
	}

	if _, err := BuildVMSubmitFile(VMSubmitArgs{SessionID: "s1"}); err == nil {
		t.Error("no image was accepted")
	}
}
