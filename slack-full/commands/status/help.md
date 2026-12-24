Read-only diagnostics for the slack pack.

Reports adapter registration state, binding(s) for a chosen session,
and recent inbound/outbound event counts so a single command replaces
the curl + jq combinations that pile up while debugging.

Examples:
  gc slack status                                # global summary
  gc slack status --session gc-83347             # detail for cos's DM session
  gc slack status --since 5m --limit 100         # last 5 minutes, scan up to 100/dir
  gc slack status --timeout 40                   # give a slow city longer
  gc slack status --json                         # machine-readable

The reads run at the same time, and --timeout (default 20 seconds) bounds
all of them together. What has not answered by then is marked unreadable;
everything else is printed.

Event window: an explicit --since is read as given. Without it, each event
list tries 10m, 2h, 48h and then 168h, widening only while fewer than
--limit events match and time is left. The output names the window really
read, so an empty list after "since 10m" says nothing about older events.
Under --json: "events.since" is the narrowest window read,
"events.windows" has each list's own, and "events.not_widened" says why a
list stopped short of 168h without filling --limit.

Sources:
  GET /v0/city/<name>/extmsg/adapters
  GET /v0/city/<name>/extmsg/bindings?session_id=<sid>   (only with --session)
  GET /v0/city/<name>/events?type=extmsg.inbound
  GET /v0/city/<name>/events?type=extmsg.outbound

Errors are non-fatal: a failed sub-query degrades that one section
rather than aborting, so a partially-degraded city still yields a
usable status. A section that could not be read is marked
"(UNREADABLE: <reason>)" and, under --json, listed under the
top-level "unreadable" key -- never shown as empty, because "I looked
and there is nothing" and "I could not look" are different answers.

Exit code: 0 when every section was read, 2 when any section could
not be. The sections that were read are printed either way.
