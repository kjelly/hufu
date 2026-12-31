---
description: Validate the ordered batch and its completion
tools: submit_result
side_effect: none
delegation: disabled
restricted-ssh:
  max_targets: 3
  allow_mutations: false
  allowed_operations: [cpu, memory, disk, service_status, recent_logs]
reasoning-effort: low
result-transport: tool
---
Only the runtime resolves scope. Never select a default or grant permission.
