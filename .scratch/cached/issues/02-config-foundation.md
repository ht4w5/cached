# 02: Config foundation — YAML + CLI precedence

**What to build:** The service reads its behavior from a YAML config file: `--config` selects it, CLI
flags override it, defaults sit underneath. Size strings ("1GiB") and durations ("30s") parse humanly;
invalid config aborts startup with clear errors; `--check-config` validates a file without serving. This
slice wires the `server`, `http`, and `log` sections; later feature slices add their own keys to the same
schema.

**Blocked by:** 01 (walking skeleton).

**Status:** ready-for-agent

- [ ] YAML drives listen address, root, Unix socket mode, and the HTTP knobs (h2c toggle, read/idle timeouts, write timeout 0 = unlimited, max header bytes, shutdown drain deadline)
- [ ] Size and duration strings parse with binary units and Go durations; malformed values fail startup with a clear message naming the key
- [ ] Precedence is observable: flag > config > default (e.g. `--listen` beats the YAML listen)
- [ ] `--check-config` validates a config (and exits 0) without starting the server; an invalid config exits non-zero
- [ ] Omitted optional sections fall back to defaults; the service still runs with flags only
- [ ] Config file loading is logged at startup (zerolog) with the effective listen address
