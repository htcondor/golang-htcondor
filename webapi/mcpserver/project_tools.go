package mcpserver

// projectTool is what a tool does for a caller limited to one project
// (ownerscope.WithProject).
type projectTool int

const (
	// projectToolRefused is a tool that does not apply the limit, so a
	// limited caller is neither offered it nor allowed to call it. It is
	// the zero value: a tool nobody classified is refused.
	projectToolRefused projectTool = iota
	// projectToolLimited is a tool that applies the limit: it reads and
	// changes only the caller's jobs in the project, and submits only to
	// the project.
	projectToolLimited
	// projectToolOpen is a tool that serves no project's data, so the
	// limit does not change its answer.
	projectToolOpen
)

// projectTools classifies every tool this server can offer.
// TestEveryToolIsClassifiedForProjectLimits fails when one is missing.
var projectTools = map[string]projectTool{
	"submit_job":                 projectToolLimited,
	"query_jobs":                 projectToolLimited,
	"get_job":                    projectToolLimited,
	"analyze_job_match":          projectToolLimited,
	"remove_job":                 projectToolLimited,
	"remove_jobs":                projectToolLimited,
	"edit_job":                   projectToolLimited,
	"hold_job":                   projectToolLimited,
	"release_job":                projectToolLimited,
	"get_job_stdout":             projectToolLimited,
	"get_job_stderr":             projectToolLimited,
	"get_job_output":             projectToolLimited,
	"upload_job_input":           projectToolLimited,
	"create_input_upload_url":    projectToolLimited,
	"create_output_download_url": projectToolLimited,
	"query_job_archive":          projectToolLimited,
	"query_job_epochs":           projectToolLimited,
	"query_transfer_history":     projectToolLimited,
	"query_history_db":           projectToolLimited,
	"query_jobs_as_of":           projectToolLimited,
	"aggregate_jobs":             projectToolLimited,
	"analyze_issues":             projectToolLimited,
	"analyze_utilization":        projectToolLimited,
	"watch_jobs":                 projectToolLimited,
	"check_watches":              projectToolLimited,
	"cancel_watch":               projectToolLimited,
	"create_watch_url":           projectToolLimited,
	"tail_job_output":            projectToolLimited,
	"exec_in_job":                projectToolLimited,
	"build_container":            projectToolLimited,
	"interactive_session_start":  projectToolLimited,
	"interactive_session_list":   projectToolLimited,
	"interactive_session_exec":   projectToolLimited,
	"interactive_session_stop":   projectToolLimited,

	"create_job_file_download_url": projectToolLimited,

	"whoami":                  projectToolOpen,
	"get_version":             projectToolOpen,
	"get_access_point_info":   projectToolOpen,
	"get_access_point_policy": projectToolOpen,
	"list_access_points":      projectToolOpen,
	"query_pool":              projectToolOpen,
	"doc_guide":               projectToolOpen,
	"doc_search":              projectToolOpen,
	"doc_page":                projectToolOpen,
	"doc_submit_syntax":       projectToolOpen,
	"doc_config_variables":    projectToolOpen,
	"doc_job_attributes":      projectToolOpen,
	"doc_machine_attributes":  projectToolOpen,
	"skills_list":             projectToolOpen,
	"skills_get":              projectToolOpen,

	// DAGMan submits a workflow's jobs itself, on the access point.
	"submit_dag": projectToolRefused,
	// Credentials and connected data are the account's, in no project.
	"store_service_credential":  projectToolRefused,
	"list_service_credentials":  projectToolRefused,
	"delete_service_credential": projectToolRefused,
	"get_credential_status":     projectToolRefused,
	"list_data":                 projectToolRefused,
	"create_data_download_url":  projectToolRefused,
	// An administrator's tool.
	"advertise_to_collector": projectToolRefused,
}

// projectToolAllowed reports whether a caller limited to a project may use
// the tool.
func projectToolAllowed(name string) bool { return projectTools[name] != projectToolRefused }
