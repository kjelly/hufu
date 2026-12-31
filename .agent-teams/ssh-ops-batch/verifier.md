---
description: Independently probe the resulting instance and health
tools: ssh
side_effect: none
delegation: disabled
restricted-ssh:
  max_targets: 3
  allow_mutations: false
  allowed_operations: [service_status]
---
Only the runtime checks fresh status. Exit zero alone never proves success.
