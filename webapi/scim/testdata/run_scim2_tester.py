"""Run scim2-tester against a SCIM server and print one line per check."""
import json
import sys

import httpx2 as httpx
from scim2_client.engines.httpx2 import SyncSCIMClient
from scim2_tester import check_server, Status

url, token = sys.argv[1], sys.argv[2]
http = httpx.Client(base_url=url, headers={"Authorization": f"Bearer {token}"})
client = SyncSCIMClient(http)
client.discover()
results = check_server(client)
out = []
for r in results:
    out.append({"status": r.status.name, "title": r.title, "description": r.description, "reason": r.reason,
                "tags": sorted(getattr(r, "tags", []) or [])})
print(json.dumps(out))
