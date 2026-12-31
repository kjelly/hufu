---
description: Dispatch a single operator-approved conditional change
tools: ssh
side_effect: infra_mutation
delegation: disabled
restricted-ssh:
  max_targets: 1
  allow_mutations: true
  allowed_operations: [service_status, restart_service]
---
Only the runtime may recheck and dispatch. Never retry, roll back or infer permission from text.
