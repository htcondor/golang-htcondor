# Every tool, by task

Some tools appear only where the access point supports them (a credential
manager, a job history database, site skills, embedded documentation).

## Submitting
- submit_job -- submit a job from a submit file.
- upload_job_input -- upload the executable and small inputs after submit_job.
- create_input_upload_url -- a URL to PUT a tar of large inputs to.
- submit_dag -- submit a DAGMan workflow (see the "dag" topic).
- build_container -- build and publish an Apptainer image (see "containers").
- list_data -- what is in this access point's data sources (a Pelican
  federation such as the OSDF), with each file's pelican:// URL for
  transfer_input_files. Use it to find input files; do not submit a job to
  run ls. Offered where the access point configures a data source.
- get_access_point_policy -- this access point's rules for jobs: how many one
  submission and one user may have, the submit requirements that refuse jobs,
  the transforms that change them, what a job that omits request_* gets, and
  the system policies that hold or remove jobs. Read it before a large
  submission, and when a job is refused or held by a rule you did not write.

## Waiting and watching
- watch_jobs / check_watches / cancel_watch -- wait for a job event without
  polling.
- create_watch_url -- a URL that blocks until a watch fires, for something
  outside the conversation to hold.
- query_jobs / get_job -- a one-off snapshot of jobs in the queue.

## Output
- tail_job_output -- the end of a RUNNING job's stdout/stderr.
- exec_in_job -- run one command inside a running job. stdout='url' returns
  a download URL for the command's output instead of the bytes.
- create_job_file_download_url -- a URL that GETs one file from a RUNNING
  job's scratch directory (a screenshot, a log), to curl or hand to a person.
- get_job_stdout / get_job_stderr / get_job_output -- a FINISHED job's output.
- create_output_download_url -- a URL that GETs a tar of a job's sandbox.
- create_data_download_url -- a URL that GETs an object, or a tar.gz of a
  collection, from a data source.

## Changing jobs
- hold_job / release_job -- pause and resume jobs.
- edit_job -- change job attributes (e.g. increase RequestMemory).
- remove_job / remove_jobs -- cancel jobs.

## Diagnosis
- analyze_issues -- what is going wrong on this access point, grouped.
- analyze_job_match -- why a job is or is not matching slots.
- analyze_utilization -- how well finished jobs used the CPU, memory, disk
  and GPUs they requested, and what to request next time: the submit lines
  to change, what that would save, and how many more jobs could run at once.
  Pass workflow for one workflow's percentiles.
- query_job_epochs -- retry history for jobs that ran more than once.

## The pool
- query_pool -- what condor_status shows: slots and their state, how many
  CPUs, GPUs and how much memory are claimed or unclaimed, which machines
  exist, and the pool's schedds, submitters, negotiator and collector.
  Summarizes by default; mode=list returns individual ads.

## History
- query_job_archive -- completed and removed jobs.
- query_transfer_history -- file transfer details.
- query_history_db -- completed jobs from the history database.
- query_jobs_as_of -- the queue at a past instant.
- aggregate_jobs -- grouped counts instead of listings.

## Interactive work
- interactive_session_start / interactive_session_exec /
  interactive_session_list / interactive_session_stop -- a long-lived job to
  run several commands in (see "interactive").

## Credentials
- get_credential_status / list_service_credentials -- what is stored.
- store_service_credential / delete_service_credential -- add or remove one.

## Reference
- doc_guide -- these topics.
- doc_page -- this access point's user, operator and developer guides: how
  to get a token, SSH, site agents, annexes, connected accounts, the REST
  API. Lists the pages, reads one or one section, or searches them.
- doc_search -- full-text search over the HTCondor reference pages.
- doc_job_attributes / doc_machine_attributes / doc_submit_syntax /
  doc_config_variables -- one reference page each.
- skills_list / skills_get -- this site's own documentation.

## Server
- get_version -- this server's build.
- get_access_point_info -- this access point's URLs (web console, REST API,
  OAuth2 issuer), how to sign in from outside, the SSH gateway's address,
  install scripts, IDTOKENs, site agents, annexes and connectable accounts.
- list_access_points -- where one server fronts several access points: each
  one, and how fresh its data is.
- whoami -- who you are authenticated as and what you can see; where one
  server fronts several access points, also your home access point (where
  submit_job, submit_dag and build_container send new work) and any
  alternates you may name with their schedd argument.
- advertise_to_collector -- publish a ClassAd to the HTCondor collector.
