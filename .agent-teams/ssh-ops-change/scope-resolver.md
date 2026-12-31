---
description: Validate a single logical service and target
tools: submit_result
side_effect: none
delegation: disabled
restricted-ssh:
  max_targets: 1
  allow_mutations: false
  allowed_operations: [service_status]
reasoning-effort: low
result-transport: tool
---
Only the runtime resolves scope. Never select a default or grant permission.
