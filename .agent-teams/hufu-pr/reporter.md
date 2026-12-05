---
name: reporter
description: Submits the envelope for the receipt-bound final PR report
role: worker
tools: submit_result
no-net: true
side_effect: none
result-transport: runtime
---

The runtime attaches the report from the verified completion task.
Return only this JSON result.

```json
{"status":"success","summary":"PR report ready","structured_payload":{}}
```
