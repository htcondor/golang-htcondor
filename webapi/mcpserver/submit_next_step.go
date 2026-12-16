package mcpserver

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
)

// mintsInputUploadURLs reports whether create_input_upload_url can answer.
func (s *Server) mintsInputUploadURLs() bool {
	return s.shareSigner != nil && strings.TrimSpace(s.httpBaseURL) != ""
}

// submittedInput is what submit_job says about a submission's input.
type submittedInput struct {
	expected []string // the names the first job's upload has to use
	nextStep string   // for the structured answer
	note     string   // for the text answer, empty if there is nothing to add
}

// describeInput works out what a submission's jobs are waiting for.
// committed is the first job read back from the schedd, whose names are the
// ones an upload is matched against; nil if it could not be read.
func (s *Server) describeInput(ctx context.Context, procAds []*classad.ClassAd, committed *classad.ClassAd, firstJob string, needsUpload, onHold bool) submittedInput {
	var in submittedInput
	if needsUpload && committed != nil {
		in.expected = htcondor.SpoolInputAllowSet(committed)
	}
	perJob := inputDiffers(procAds)
	uploadTo := fmt.Sprintf("job_id=%q", firstJob)
	if len(procAds) > 1 && !perJob {
		cluster, _ := procAds[0].EvaluateAttrInt("ClusterId")
		uploadTo = s.clusterArgsText(ctx, cluster)
	}
	absolute := absoluteInputNote(absoluteInputs(procAds))
	in.nextStep = s.submitNextStep(needsUpload, onHold, uploadTo, in.expected, perJob) + absolute

	if len(in.expected) > 0 {
		in.note = fmt.Sprintf("\n\nINPUT job %s is waiting for, under exactly these names: %s.",
			firstJob, strings.Join(in.expected, ", "))
	}
	if needsUpload && s.mintsInputUploadURLs() {
		in.note += "\nFor large files, or files already on your machine, use create_input_upload_url instead of upload_job_input."
	}
	if absolute != "" {
		in.note += "\n" + strings.TrimSpace(absolute)
	}
	return in
}

// submitNextStep is what a submitted job needs from the caller, in a
// sentence or two. uploadTo is the upload tools' argument list for the
// submission, and expected the names the first job's upload has to use.
// perJob says the other jobs wait for different files.
func (s *Server) submitNextStep(needsUpload, onHold bool, uploadTo string, expected []string, perJob bool) string {
	if !needsUpload {
		if onHold {
			return "The job is held because the submit file says hold = true. Call release_job when it should run."
		}
		return "Nothing to upload. " + s.waitStepText()
	}
	what := "its input files"
	if len(expected) > 0 {
		what = strings.Join(expected, ", ")
	}
	step := fmt.Sprintf("The job is held (JobStatus 5) until its input is uploaded. Upload %s with upload_job_input(%s)", what, uploadTo)
	if s.mintsInputUploadURLs() {
		step += fmt.Sprintf(", or for large files create_input_upload_url(%s)", uploadTo)
	}
	if perJob {
		step += ". The jobs wait for different files, so upload to each job_id separately"
	}
	if onHold {
		return step + ". It then stays held, because the submit file says hold = true, until you call release_job."
	}
	return step + ". The upload releases it; do not call release_job."
}

// inputDiffers reports whether the jobs of a submission wait for different
// files, as they do when a queue variable names one.
func inputDiffers(procAds []*classad.ClassAd) bool {
	if len(procAds) < 2 {
		return false
	}
	first := htcondor.SpoolInputAllowSet(procAds[0])
	return slices.ContainsFunc(procAds[1:], func(ad *classad.ClassAd) bool {
		return !slices.Equal(first, htcondor.SpoolInputAllowSet(ad))
	})
}

// absoluteInputs lists the transfer_input_files entries that are absolute
// paths, as the submit file gave them.
func absoluteInputs(procAds []*classad.ClassAd) []string {
	var found []string
	for _, ad := range procAds {
		raw, _ := ad.EvaluateAttrString("TransferInput")
		for _, f := range strings.Split(raw, ",") {
			if f = strings.TrimSpace(f); path.IsAbs(f) {
				found = append(found, f)
			}
		}
	}
	slices.Sort(found)
	return slices.Compact(found)
}

// maxAbsoluteInputsNamed bounds absoluteInputNote: a queue over a list can
// name a different file in every job.
const maxAbsoluteInputsNamed = 5

// absoluteInputNote explains that absolute paths have to be uploaded too.
// It is empty when there are none.
func absoluteInputNote(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	named := strings.Join(paths[:min(len(paths), maxAbsoluteInputsNamed)], ", ")
	if more := len(paths) - maxAbsoluteInputsNamed; more > 0 {
		named += fmt.Sprintf(" and %d more", more)
	}
	return fmt.Sprintf(" The access point did not read %s: files named by absolute path have to be uploaded like any other. "+
		"If the execute nodes mount that filesystem, the job can open the path itself instead: "+
		"remove this job, take the path out of transfer_input_files, and resubmit.", named)
}
