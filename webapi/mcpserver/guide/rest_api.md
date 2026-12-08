# Writing your own client

The server answering these tools also serves a REST API, on the same host
as this MCP endpoint. Use it when the work is to build something that
talks to the access point by itself -- a web portal, a script, a
pipeline's submit step -- rather than to run jobs from this
conversation. The job tools here are built on the same endpoints listed
below.

A submit description sent to the API follows the same rules as one sent
through the tools (see the "submit_files" topic).
