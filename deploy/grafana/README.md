# cached — Grafana dashboard

`cached-overview.json` is an importable Grafana dashboard for the Prometheus
metrics served by `cached`'s admin listener at `/metrics`.

Scrape the admin listener (`admin.listen`, e.g. `127.0.0.1:9090`) with Prometheus
or Grafana Alloy. The dashboard selects the Prometheus data source and the
`job` label(s) whose series include `cached_responses_total`, so the scraper's
job label is what populates the **Job** dropdown.

Panels cover:

- serving decisions (`cached_responses_total{decision}`) and response mix
- latency percentiles and distribution (`cached_request_duration_seconds_*`)
- cache vs disk byte rates (`cached_bytes_served_total{source}`)
- fills by mode (`cached_fills_total{mode}`) and rule decisions (`kind`)
- reservation-budget refusal rate and total (`cached_reservation_refused_total`)
- disk read rate limit configured/admitted throughput and throttling pressure
  (`cached_disk_read_*`)
- restart prefill state, progress, and outcomes (`cached_prefill_*`) plus
  entry-list save errors (`cached_entry_list_save_errors_total`)
- entries, evictions, accounted vs reserved memory
- per-shard accounted/reserved bytes (`shard`) for skew inspection
- reconcile drift and integrity failures (`cached_reconcile_drift_total`,
  `cached_integrity_failures_total`)
- build identity (`cached_build_info`)

## Import in the UI

Dashboards → New → Import → upload `cached-overview.json` → pick the
Prometheus data source. UID is `cached-overview`.

## Provision from files

Copy the dashboard JSON into Grafana's dashboard provider directory and load
`provisioning.yaml` as a dashboard provider (usually
`/etc/grafana/provisioning/dashboards/cached.yaml`), with the provider path
pointing at the directory holding the JSON.

## Push via the HTTP API

```bash
GRAFANA=https://grafana.example.com
TOKEN=<token with dashboards:write>

jq -n --slurpfile dash deploy/grafana/cached-overview.json \
  '{dashboard: $dash[0], folderUid: "", overwrite: true, message: "update cached overview"}' \
  > /tmp/cached-dashboard-payload.json
jq empty /tmp/cached-dashboard-payload.json

RESP=$(curl -s -X POST -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  "$GRAFANA/api/dashboards/db" -d @/tmp/cached-dashboard-payload.json)
echo "$RESP" | jq '{status, uid, url, version}'

# Verify the round-trip: title + panel count should match.
curl -s -H "Authorization: Bearer $TOKEN" \
  "$GRAFANA/api/dashboards/uid/cached-overview" \
  | jq '{title: .dashboard.title, panels: (.dashboard.panels | length)}'
```
