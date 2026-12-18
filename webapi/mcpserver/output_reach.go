package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
)

// outputToolScope is the part of every output tool's description that
// says which jobs it can reach.
const outputToolScope = " Works only while the job is in the queue. A job submitted with submit_job or " +
	"submit_dag is spooled and stays in the queue for up to 10 days after it finishes. A job " +
	"submitted any other way -- condor_submit on the access point, or a node job of a DAG -- is not " +
	"spooled and leaves the queue as soon as it finishes, after which its output cannot be read here. " +
	"For a DAG node, read the workflow's job instead (get_job_output on the DAGMan job id): node " +
	"output lands in the workflow's directory."

// jobGoneError explains why the output tools cannot find a job: it has
// left the queue, or it never existed. constraint selects the job and is
// already confined to the caller's own jobs.
func (s *Server) jobGoneError(ctx context.Context, jobID, constraint string) error {
	records, err := s.scheddFor(ctx).QueryHistoryWithOptions(ctx, constraint, &htcondor.HistoryQueryOptions{
		Source:     htcondor.HistorySourceJobHistory,
		Projection: []string{"JobStatus", "Iwd", "SUBMIT_Iwd", "DAGManJobId"},
		Backwards:  true,
		Limit:      1,
	})
	if err != nil || len(records) == 0 {
		return fmt.Errorf("job %s is not in the queue, and it is not among the recently finished jobs "+
			"either; check the job id with query_jobs or query_job_archive", jobID)
	}
	return errors.New(leftQueueMessage(jobID, records[0]))
}

// leftQueueMessage says where a job's output went once the job left the
// queue. ad is the job's history record.
func leftQueueMessage(jobID string, ad *classad.ClassAd) string {
	how := "finished and left the queue"
	if status, _ := ad.EvaluateAttrInt("JobStatus"); status == 3 {
		how = "was removed and has left the queue"
	}
	msg := fmt.Sprintf("Job %s %s; its output can only be read here while a job is in the queue.", jobID, how)

	if dag, ok := ad.EvaluateAttrInt("DAGManJobId"); ok && dag > 0 {
		return msg + fmt.Sprintf(" It is a node of the DAGMan workflow %d, and node jobs write their output "+
			"into the workflow's directory: call get_job_output with job_id=\"%d.0\" to read it.", dag, dag)
	}
	if spooled, _ := ad.EvaluateAttrString("SUBMIT_Iwd"); strings.TrimSpace(spooled) != "" {
		return msg + " It was spooled, and its spool was deleted when it left: a job submitted with " +
			"submit_job or submit_dag stays in the queue for up to 10 days after it finishes, unless " +
			"its submit file sets leave_in_queue."
	}
	where := "its working directory"
	if iwd, _ := ad.EvaluateAttrString("Iwd"); strings.TrimSpace(iwd) != "" {
		where = iwd
	}
	return msg + fmt.Sprintf(" It was not submitted through this server (condor_submit on the access "+
		"point, for example), so it was not spooled: its output was written to %s on the access point, "+
		"which these tools cannot read.", where)
}

// notRunYetMessage explains a job with no output because it has not
// finished. It is empty when that is not the reason.
func notRunYetMessage(jobID string, status, universe int64) string {
	const schedulerUniverse = 7
	switch {
	case universe == schedulerUniverse:
		// A scheduler-universe job writes into its spool in place, so
		// its files are there while it runs.
		return ""
	case status == 1:
		return fmt.Sprintf("Job %s has not started yet, so it has no output.", jobID)
	case status == 2:
		return fmt.Sprintf("Job %s is still running: its output comes back to the access point when it "+
			"finishes. To read it now, use tail_job_output for stdout and stderr, or exec_in_job "+
			"for other files.", jobID)
	}
	return ""
}

// jobOutputState looks the job up before its sandbox is fetched. It
// returns an error for a job that is not in the queue, and otherwise a
// note for a job that has not finished, which is empty when there is
// nothing to add. constraint selects the job and is owner-scoped.
func (s *Server) jobOutputState(ctx context.Context, jobID, constraint string) (string, error) {
	opts, ok := s.selfScopedQueryOptions(ctx, &htcondor.QueryOptions{
		Projection: []string{"ClusterId", "ProcId", "JobStatus", "JobUniverse"},
	})
	if !ok {
		return "", nil
	}
	ads, _, err := s.scheddFor(ctx).QueryWithOptions(ctx, constraint, opts)
	if err != nil {
		// The sandbox fetch reports its own failure.
		return "", nil
	}
	if len(ads) == 0 {
		return "", s.jobGoneError(ctx, jobID, constraint)
	}
	status, _ := ads[0].EvaluateAttrInt("JobStatus")
	universe, _ := ads[0].EvaluateAttrInt("JobUniverse")
	return notRunYetMessage(jobID, status, universe), nil
}
