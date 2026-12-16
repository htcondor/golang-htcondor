# Submit files

## A minimal submit file

A submit file that uploads a custom script:

    executable = my_script.sh
    log        = job.log
    output     = output.txt
    error      = error.txt
    request_cpus   = 1
    request_memory = 1024
    request_disk   = 1024
    queue 1

The "queue" line determines how many job processes to create. Upload
my_script.sh with upload_job_input after submit_job.

To size request_cpus, request_memory and request_disk for work you have run
before, ask analyze_utilization: it compares what past jobs of the same
workflow requested with what they used and gives the lines to change.

## One job per row of a list

Write the rows in the submit file itself, one per line:

    arguments = $(seed) $(name)
    output    = run-$(ProcId).out
    queue seed, name from (
        1 alpha
        2 beta
    )

Hundreds of rows are fine. The limit is the access point's
MAX_JOBS_PER_SUBMISSION, which get_access_point_policy reports.

The submit file is read without access to any filesystem or environment.
`queue ... from <file>`, `queue ... matching <pattern>` and `include` are
refused, and $ENV(NAME) is not expanded: the job gets that text as written.

## transfer_executable

By default, HTCondor transfers the executable to the remote machine. If the
executable is a standard system command (e.g. /bin/bash, /usr/bin/python3,
/usr/bin/env), set transfer_executable = false so HTCondor uses the command
already installed on the execute node and you do not need to upload it:

    executable = /bin/bash
    transfer_executable = false
    arguments  = -c "echo Hello World"
    log        = job.log
    output     = output.txt
    error      = error.txt
    queue 1

When transfer_executable = false AND no transfer_input_files are specified,
the job does not need input spooling and goes directly to Idle.

Any other executable is copied to the job's scratch directory and runs from
there, including a script on a shared filesystem such as /home. A script that
finds its repository or its data relative to itself ($0, BASH_SOURCE,
__file__) will not find them. If the execute nodes mount that filesystem, set
transfer_executable = false and give the script's absolute path, so that it
runs in place; otherwise send the files it needs with transfer_input_files.

Leaving transfer_executable at the default with a system-path executable does
not fail at submit time in HTCondor itself: the executable is spool-copied, the copy does
not exist, and the job holds on file transfer (HoldReasonCode 13,
HoldReasonSubCode 2). submit_job rejects that combination up front.

## $(...) is macro expansion, not shell substitution

The submit parser expands every $(...) itself, so the shell never sees it; an
undefined name expands to an empty string and the job runs with a corrupted
command line:

    arguments = -c "echo HOST:$(hostname)"   # bash receives: -c "echo HOST:"

$(Cluster), $(Process), $(ProcId), $(ItemIndex), $(Step), $(Row) and
submit-file macros are the intended use. To run shell commands, write a
script, name it as the executable, and upload it with upload_job_input.
submit_job warns when a $(...) name is undefined, but the job is already
submitted by then.

## The submitting environment is not the job's

getenv is silently ignored here: it would capture the environment of this
server, not yours. Set what the job needs with `environment = "NAME=value OTHER=value"`
(the quoted form, space separated).

## Looking things up

doc_submit_syntax finds any submit command in the HTCondor manual;
doc_job_attributes explains the job attribute a command turns into.
