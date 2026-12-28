package desktop

// A desktop from a VM image: a VM-universe job that boots a disk image
// and shows the VM's own display. The image must start straight into a
// logged-in desktop; nothing runs inside the VM on the session's
// behalf.
//
// The job declares jobvnc.VMSocketName as its desktop. An execute point
// that puts the VM's display on a socket publishes it under that name,
// and the job is reached like a container desktop; on one that does
// not, the server reaches the display by other means (jobvnc's vm.go).
// Either way the submit file is the same.

import (
	"fmt"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/appjob"
	"github.com/htcondor/golang-htcondor/webapi/jobvnc"
)

// VMExecutableName names a VM desktop's job. VM universe runs no
// executable; the name is only a label.
const VMExecutableName = "desktop-vm"

// VMSessionFile is the one file spooled with a VM desktop. A job
// submitted remotely is held until its files are spooled, and the disk
// image is a URL the execute point downloads itself, which leaves
// nothing to spool without it.
const VMSessionFile = "desktop-session.txt"

// vmDiskFormats are the disk image file extensions accepted, and the
// format each is read as.
var vmDiskFormats = map[string]string{
	".qcow2": "qcow2",
	".img":   "raw",
	".raw":   "raw",
}

// BadVMImageError is the reason a disk image source is refused. Its text
// is shown to the person launching the desktop.
type BadVMImageError struct{ Detail string }

func (e *BadVMImageError) Error() string { return e.Detail }

// VMDisk checks a VM image source and returns the vm_disk value for it.
//
// The source is a URL the execute point downloads (osdf://,
// pelican://, https://, ...), saved in the sandbox under the last
// element of its path. That name goes into vm_disk, whose fields are
// separated by ':' and ',', so it is kept to plain characters.
func VMDisk(image string) (string, error) {
	image = strings.TrimSpace(image)
	if image == "" {
		return "", &BadVMImageError{Detail: "a desktop from a VM image needs a disk image"}
	}
	if appjob.HasWhitespace(image) || strings.Contains(image, ",") {
		return "", &BadVMImageError{Detail: "the disk image's address contains a space or a comma"}
	}
	u, err := url.Parse(image)
	if err != nil || u.Scheme == "" || !strings.Contains(image, "://") {
		return "", &BadVMImageError{Detail: "the disk image must be given as a URL the execute machine can download, such as osdf:///path/to/desktop.qcow2"}
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", &BadVMImageError{Detail: "the disk image's URL may not carry a query or a fragment"}
	}
	name := path.Base(u.Path)
	if name == "." || name == "/" || name == "" {
		return "", &BadVMImageError{Detail: "the disk image's URL names no file"}
	}
	for _, r := range name {
		ok := r == '.' || r == '_' || r == '-' ||
			(r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if !ok {
			return "", &BadVMImageError{Detail: fmt.Sprintf("the disk image's file name %q may contain only letters, digits, '.', '_' and '-'", name)}
		}
	}
	// A file name containing "iso" is attached as a CD-ROM.
	if strings.Contains(name, "iso") {
		return "", &BadVMImageError{Detail: fmt.Sprintf("the disk image's file name %q contains \"iso\", which is attached as a CD-ROM; rename it", name)}
	}
	format, ok := vmDiskFormats[strings.ToLower(path.Ext(name))]
	if !ok {
		return "", &BadVMImageError{Detail: fmt.Sprintf("the disk image %q must end in .qcow2, .img or .raw", name)}
	}
	return name + ":vda:w:" + format, nil
}

// VMSubmitArgs configures a VM desktop's job.
type VMSubmitArgs struct {
	// SessionID names the session; it goes in the JobBatchName.
	SessionID string

	// Image is the disk image's URL; see VMDisk.
	Image string

	// Cpus and MemoryMB are the VM's, and what the job requests.
	Cpus     int
	MemoryMB int
	// DiskMB is the scratch space requested, which holds the image.
	DiskMB int

	// MaxLifetime is the schedd-enforced ceiling. Zero means none.
	MaxLifetime time.Duration

	// ExtraRequirements is the operator's interactive-requirements
	// expression.
	ExtraRequirements string

	// CallerSubmitLines are the user's own submit commands; validated
	// by the caller. ExtraSubmitLines are the operator's, appended
	// last so operator policy wins.
	CallerSubmitLines string
	ExtraSubmitLines  string

	// DisplayName is the name the person gave the session.
	DisplayName string
}

// BuildVMSubmitFile renders a VM desktop's job.
func BuildVMSubmitFile(a VMSubmitArgs) (string, error) {
	disk, err := VMDisk(a.Image)
	if err != nil {
		return "", err
	}
	return appjob.BuildSubmitFile(appjob.Submit{
		Title:             "desktop session",
		SessionID:         a.SessionID,
		Universe:          "vm",
		Image:             strings.TrimSpace(a.Image),
		VMDisk:            disk,
		InputFiles:        []string{VMSessionFile},
		Cpus:              a.Cpus,
		MemoryMB:          a.MemoryMB,
		DiskMB:            a.DiskMB,
		MaxLifetime:       a.MaxLifetime,
		ExtraRequirements: a.ExtraRequirements,
		CallerSubmitLines: a.CallerSubmitLines,
		ExtraSubmitLines:  a.ExtraSubmitLines,
		Executable:        VMExecutableName,
		BatchName:         BatchName(a.SessionID),
		AppValue:          AppAttrValue,
		DisplayName:       a.DisplayName,
		LogBase:           "desktop",
		VNCSocket:         jobvnc.VMSocketName,
	})
}

// VMSessionNote is the content of VMSessionFile.
func VMSessionNote(sessionID, image string) string {
	return fmt.Sprintf("Desktop session %s, from the VM image %s.\n", sessionID, image)
}
