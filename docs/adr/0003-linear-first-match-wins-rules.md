# Linear first-match-wins path rules

Rules are evaluated in config order, first match wins — like nginx locations and nftables, exceptions are
expressed by ordering a more specific rule first. Auto-ordering by "specificity"
(exact > prefix > suffix > regex > size) was rejected: precedence across matcher kinds is unpredictable
(regex vs prefix ties), and exception policies ("cache /debian/ except .iso") become inexpressible.

Rules compile once at startup and fail fast on unknown aspect values, invalid regex/glob, or malformed
conditions. Config and rule changes are restart-only in v1 (`restart: unless-stopped` is the rollout
mechanism); `/api/config` dumps the effective compiled state.
