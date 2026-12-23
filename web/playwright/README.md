# Playwright smoke tests

End-to-end smoke tests for the FlowScope web SPA, run against the
docker-compose stack (CI) or a local stack (dev). See TASKS.md #18
and the PR that landed this directory for context.

## One-time setup

From the `web/` directory:

```bash
npm install
npm run e2e:install
```

The second command downloads the Chromium browser Playwright
uses. On Linux it also installs the OS packages Chromium needs
(`--with-deps`).

## Running locally

The tests do NOT start a dev server — they expect the compose
stack to already be running. From the repo root:

```bash
make bootstrap-secrets      # one-time: create secrets/snmp_master
docker compose up -d --build
```

Then from `web/`:

```bash
npm run e2e
```

The `baseURL` in `playwright.config.ts` points at
`http://localhost`, which is the nginx in the `web` container.

## Debugging

```bash
npm run e2e:ui
```

opens the Playwright UI mode for interactive test development —
hover any step in the timeline to see the DOM state at that moment.

## v1 scope

Smoke scenarios covering the critical user paths an operator would
notice immediately if broken:

1. Overview loads (brand bar + health panel).
2. Top tab navigation (Overview / Flows / Devices / Alerts / Settings).
3. Devices rail renders rows or empty state.
4. Walk-now click on the first device reaches the API (regression-canary
   for PR #49).
5. Devices → Neighbors sub-tab mounts (neighbors table or empty state).
6. Settings → Auth & tokens form is interactive. The OIDC sign-in
   policy controls (allowed domains, default access, admin emails,
   verified email) render, and a save the api refuses shows its message
   under the field; a config that is enabled with no allowed domain
   (stubbed) says sign-in is blocked; correcting a refused field takes
   its message away; and the app loads at `/?auth_error=<reason>`,
   where the api sends a refused login (the stack is open, so there is
   no sign-in page to show the reason: that is spec 23).
7. Alerts tab renders; click-to-detail-modal opens when rows exist.
8. A render crash stays inside its tab; Retry redraws it.
9. Switching the theme repaints the page and redraws every chart.
10. Flows → Investigate → export CSV has no row limit: the button counts
    the matching rows and shows that and an approximate size, asks first
    above a million rows, then hands the file to the browser as a
    download of its own (a form post, no token in the URL) holding the
    filtered rows. A count that fails still offers the download, a
    download the api refuses shows its reason beside the button, and an
    export the api has not answered yet survives a second export and
    leaving the view.
11. Tables sort and resize: Investigate's in/out toggle moves the
    interface chip (URL and query follow), its headers re-sort on the
    server, a client-sorted table (Settings → Exporters) flips its rows,
    a dragged column width survives a reload and Alt + double-click
    resets it, the Devices rail folds and stays folded across a reload, and
    saving the first allowlist row asks before turning deny-by-default on.
12. The top strip shows every interface with counter samples (not the
    capped list length) and exporters heard / devices known; a failed
    exporter read shows "error".
13. Flows → Investigate interface picker: interfaces without flows in
    the chosen direction are marked, and an empty result for such an
    interface names it and offers the interfaces that carried flows. A
    device with no flows to show on any interface (silent, or a hidden
    sender) is named as the reason instead, and no port is marked.
14. Devices → forget device: asks first, shows the refusal for a device
    that is still reporting, and on success drops it from the rail and
    goes back to the fleet table without it (every request stubbed).
15. Overview accuracy (every request stubbed): device state comes from
    last_heard on the server's clock (reporting / down / SNMP only, in
    the state counts and the needs-attention list),
    the ingest tile is the last-60-seconds rate, retention is the flow
    history kept, acknowledged alerts count as unresolved and "all
    clear" needs none, alert age is since the first open, the loss
    header names exporters with sequence gaps, and ingest drops are the
    change between polls. An ingest that reports nothing about syslog
    shows "n/a" for it; with only `/api/health/ingest` stubbed, the
    syslog figures (received, malformed, dropped) are the change
    between polls with every reason listed and do not move the flow
    parse verdict, and a switched-off syslog listener is said to be
    off.
16. Devices → Discovered (every request stubbed): in approval mode the
    rail entry counts the senders waiting; a sender is added or ignored
    from its row, several from a selection, a refused address is named
    and stays waiting, the empty inbox says what the mode is and where
    to change it, and the ignored filter shows who ignored each sender
    and stops ignoring one. In auto mode the entry appears only once a
    sender is ignored, and "forget and ignore" sends the forget with
    ignore=1. A request that fails as a whole keeps the selection,
    emptying a later page steps back to one with rows, the folded rail
    marks senders waiting, and the forget dialog in approval mode says
    a returning device waits under Discovered.
17. Timezone setting (config stubbed): the top strip clock is shown in
    the zone from Settings > General, and a zone the browser does not
    know falls back to UTC without breaking the page.
18. Overview and Devices for a large fleet (devices, loss, alerts and
    the Discovered inbox stubbed):
    Overview shows counts by state, at most ten devices that need
    attention (down, then alerting, then losing datagrams) each with
    its reason, and the top ten by traffic, all linking into the
    Devices tab; a failed alerts, loss or device fetch is never shown as
    "all clear" or as no devices; loss from a sender that is not a
    listed device is counted on Overview and shown under the fleet
    table and in its CSV. The Devices tab opens on the fleet table:
    50 rows a page over 120 devices, sort and filters over all of them,
    filter, sort and page in the URL, the "show only" refinements each
    counted over the whole fleet and the selected state segment shown
    whole, a row opens its device and the
    way back keeps the view, and the CSV export holds the filtered
    rows with formula-like names made safe. Each row names the device's
    vendor and model from its sysObjectID and sysDescr (the exact model
    for Arista, shown whole, "—" when SNMP has not said); a vendor filter lists the
    vendors present with counts and is kept in the URL (`dvendor`), the
    text filter matches vendor and model, the column sorts, and the CSV
    has both. A rail group lists 50
    devices until asked for all; the rail filter searches every device.
19. Header search (`/api/search`, the device list, the device and its
    interfaces stubbed): Ctrl+K and "/" focus the box, one character is
    not searched for, a device and an interface are listed, the arrow
    keys move the active row and Enter opens the device on the Devices
    tab, a click opens the interface on that device's Interfaces
    sub-tab (`?iface=`), Escape and a click outside close the list. An
    address, a port or an AS number lists flow searches that open
    Flows → Investigate with that filter. A failed search shows an
    error row, not "no matches". While an answer is on the way no row
    the typed text rules out is listed. On Flows → Investigate (flow
    list stubbed) Enter on a search row does not also open a flow, and
    under the flow drawer the shortcuts leave the focus alone.
20. Flows → Live tail follows the filter chips (/api/flows/recent
    stubbed): with a chip in the URL the request carries it and the
    tail says it is filtered, without chips it says "all exporters";
    clicking a value in a row adds the chip and stays on Live tail; a
    filtered tail with no rows says nothing matched in the window.
21. Column resizing and pinned row actions, on Flows → Investigate at
    1280x800 (flow list stubbed): the "inspect →" button is on screen
    without scrolling a table wider than the page, and stays there with
    the table scrolled fully right and back; the button, and a click on
    a row away from its filter values, open the flow drawer. Dragging a
    column handle 90px makes that column 90px wider and leaves the
    column before it where it was, does not re-sort, and the width
    survives a reload; a double-click fits the column to its content,
    Alt + double-click puts every column back. A double-click on a row
    leaves the drawer open. With the table scrolled fully right, the
    handle beside the pinned column takes a press at its right end,
    follows the pointer while its column is narrowed, and a fit leaves
    the table scrolled. A src → dst header saved at 56px keeps its
    second sort button out of the next header.
22. Port-channel membership (inventory, per-interface totals, the flow
    list and the device stubbed): the Investigate interface picker
    lists a member with no flows of its own under its port-channel,
    labelled "member of …"; picking it filters on the port-channel,
    says so in one line that survives a reload (`_via_<key>` in the
    URL) and offers the member itself; a member with flows of its own
    is picked as before; flipping in/out on a swapped filter decides
    the swap again for that direction; the empty result for a member
    names its port-channel and offers it, also when the totals are too
    long to prove the member had no flows; a note the device does not confirm is
    not shown; and the device's interface table shows which
    port-channel a port is in and a port-channel's members.
23. The sign-in page. The stack is open, so the spec puts a gate in
    front of it: `/api/config/effective` is stubbed to say auth is
    required, and every other `/api/` request gets 401 unless it
    carries the spec's token (then it goes through to the real stack).
    A 401 to the bootstrap check shows the sign-in page and no app
    shell, after one request, not an app's worth; a wrong token shows
    the inline error and stores nothing, and an api that cannot be
    reached is reported as that, not as a wrong token, and neither is a
    right token the browser refuses to store; the right token
    shows the app at the deep link asked for without a reload, stored
    in localStorage and never in the address; "Sign in with SSO" is
    there only with `oidc_enabled`, goes to `/auth/login` (stubbed)
    only on a click, and the deep link is restored on the "/" the
    callback returns to; a login the api refused
    (`/?auth_error=<reason>`) shows what the reason means, never text
    from the address, and the reason is taken out of the address; an open api, stubbed and as the stack really
    is, shows the app directly; a 401 mid-session shows the
    session-ended line and signing in again carries on at the same
    address; "sign out" in the header lands on the sign-in page; with
    reduced motion the background is a still picture that ignores the
    pointer.
24. Unknown paths (`24-unknown-path.spec.ts`): `/fruitbasket`, `/login`
    and a nested path are each answered 404 and show "No such page"
    with the path, not the dashboard, and ask the api for nothing; the
    link goes to `/`; `/?tab=devices` is still answered 200 with the
    app; `/healthcheck` is answered 200 with `status: ok` as JSON, and
    `/healthcheck/x` 404.
25. The page fits the window (`25-page-fits-window.spec.ts`): at 1280
    and at 1100 pixels wide the tab panel is as wide as the window, not
    wider, and the account group at the right end of the header is
    inside it. The header's tabs used to push the whole page past
    the right edge by their counts' width.
26. The Alerts tab's severity filter (`26-alerts-severity-filter.spec.ts`),
    with the alerts stubbed: All / Critical / Warning / Info narrow the
    list and show how many alerts of the list each has; a severity with
    none says so and offers the rest; the filter stays when the state
    changes; state and severity are in the address, survive a reload,
    and leave the address with the tab; a summary tile goes to its
    list.
27. Nothing is asked of another host (`27-no-external-requests.spec.ts`):
    walking every tab makes no request outside the app's own origin,
    and IBM Plex Sans and IBM Plex Mono load from the bundle. The fonts
    used to come from a font service.
28. Flows → Anomalies (`28-anomalies.spec.ts`), with `/api/anomalies`
    stubbed: the sub-view lists each anomaly with when it opened and
    whether it is ongoing or how long it lasted, its pair, and its
    ratio and bytes against the baseline; the 1h / 24h / 7d window is
    in the address, survives a reload and leaves the address with the
    tab; an empty window says so; a failed request is shown as a
    failure and never as "no anomalies"; a row's "investigate" opens
    Investigate with the pair as its only chips and the page range
    set to the time of the anomaly.
29. Anomalies in context (`29-anomalies-in-context.spec.ts`), with
    `/api/anomalies`, `/api/alerts` and the alert detail stubbed: the
    Anomalies list narrowed to one device from the address
    (`anomalies_device`) shows the device as a chip, asks the api for
    that device, survives a reload and a change of window, and
    removing the chip shows every device again; a row's device
    narrows the list too; the parameter leaves the address with the
    tab. An alert's detail lists the anomalies on its device from an
    hour before it opened (five rows, "+N more"), and its link lands
    on the narrowed list; the section is absent for an alert about
    no device, says none when there are none, and says the lookup
    failed when it did. Investigate shows its one-line notice when
    its device filter has anomalies in the range, and nothing when
    it has none.
30. Devices → Topology (`30-topology-trace.spec.ts`), with
    `/api/topology`, `/api/topology/trace`, `/api/devices` and
    `/api/flows/list` stubbed (29 is kept for Anomalies stage 2): the
    rail entry (under All devices, above Discovered) opens the map of
    the whole network; a click on a device centres on it, and then
    the hops selector, the search box and the unmonitored toggle
    change what is drawn and are in the address,
    survive a reload and leave the address with the tab; a pair with
    parallel links lists each; a link and a device are buttons that
    name themselves, Enter or Space picks the one the keyboard is on,
    Escape lets go of a link, and the keyboard stays on a device the
    map was centred on with it; a graph of more than 60 devices says
    how many it left out; a failed graph is an error and never an
    empty map. A trace opened from the address asks for the flow and
    the page's time range once, shows the hops, the inferred steps,
    the gap, the caveats and the clamped-range line, switches
    direction without asking again and marks the path on the map; a
    mistyped address is refused in the page; a failed trace shows the
    server's reason; a flow's drawer lands on the trace with the
    5-tuple and the time range filled in.
31. A device's Logs sub-tab (`31-device-logs.spec.ts`), with every
    answer the Devices tab reads for the two stubbed devices stubbed,
    `/api/devices/{exporter}/logs` included: the sub-tab lists the
    messages newest first with the receive time, the severity as a
    word, the app and the message, and shows the device's own clock
    when it is far from the receive time; the sub-tab, the severity
    filter and the text filter are in the address, go to the api as
    `severity` and `q` (the text once typing pauses, not per key),
    survive a reload, and leave the address with the sub-tab and with
    the tab; another device keeps the sub-tab and drops the filter;
    "load older" sends the cursor, lists no row twice and ends with
    "end of range"; an empty range says what to configure on the
    device, and an empty filter says the filter matched nothing; a
    500 and a 404 are shown as failures and never as "no logs"; markup
    and control characters in a message are drawn as text and a
    1500-character token does not widen the page; no other sub-tab
    asks for logs.
32. The temperature unit (`32-temperature-unit.spec.ts`), with the
    effective config, the general settings and one device's sensors
    stubbed (stored in Celsius, as the api returns them): the
    temperature tile and its expanded chart legend read in Fahrenheit
    by default and in Celsius when the site setting says so, a fan is
    never converted, and Settings → General saves the chosen unit as
    `temperature_unit`; the power tile counts the power supplies, and
    an optic's own sensors are left out of every tile and counted in
    a note; a device that sends IPFIX is badged IPFIX.
33. A flow-only device's interfaces (`33-flow-only-interfaces.spec.ts`),
    with every answer stubbed: a device whose interface rows come from
    flow records lists them, labels the table and the chart as flow
    estimates and says it sends no counters; a device with counters is
    still labelled as counters.

34. Neighbours the other end reported (`34-neighbors-seen-by.spec.ts`),
    with every answer stubbed: a device whose own neighbour table is
    empty lists the links another device reported about it, and the
    reporting device opens from its name; a link the device reported
    itself is not listed twice; and the SNMP badge stays on a device
    walked every 15 minutes ten minutes after its last walk, and is
    gone from one walked every minute.

35. Event markers on an interface's rate chart
    (`35-chart-markers.spec.ts`). The first test runs against whatever
    the stack holds and is skipped with no device or no interface: the
    "Events" switch is on by default and out of the address, the count
    under the chart (or the note that it could not be read) renders,
    no glyph is drawn when the count is zero and the glyphs never hold
    more events than were counted, and switching it off writes
    `events=0` and takes the markers and the count away. The others
    stub every answer: three alerts and six anomalies in the window
    are drawn as four glyphs (two clusters, with counts), an alert on
    another device or from before the window is not; hover and
    keyboard focus show what a glyph is, the first three of a cluster
    and "+N more", and Escape puts the note away; the alerts are asked
    for in one request (every state, the device, the window); a glyph
    for one alert opens that alert's detail over the device's list
    (`alert=`, `alerts_device=`), and the counts link to Alerts and to
    Flows → Anomalies for the device; the device's header links to its
    alerts; the switch stays off across a reload; and a failed
    lookup leaves the chart drawn with "anomalies unavailable" or
    "events unavailable" beside it.

36. The live stream (`36-live-stream.spec.ts`), against the real
    stack with nothing stubbed: the page opens one WebSocket to
    `/api/stream` through nginx, with no token in its address and an
    auth frame first; the Overview's streams are subscribed and their
    frames arrive; a query the stream is feeding is not polled over two
    of its intervals; the live tail's rows arrive as frames and pausing
    it unsubscribes.

37. A link to one alert, and the Alerts tab on one device
    (`37-alerts-deeplink.spec.ts`), with the alert answers stubbed:
    `?tab=alerts&alert=<id>` opens that alert's detail on load,
    closing it (the close button or Escape) takes `alert=` out of the
    address and clicking a row puts it in; an alert closed days ago,
    in no list on screen, is fetched by id; an id no alert has shows
    "Alert not found" in the drawer; `?alerts_device=` is asked of the
    api, shown as a chip, kept across states and cleared by the chip;
    and both parameters are dropped when another tab opens.

38. Retention in Settings → General (`38-retention-settings.spec.ts`),
    with the settings and retention answers stubbed: each table shows
    the TTL in force, its size and an estimate at the days entered;
    below 8 days of flow retention the baseline warning shows; an
    out-of-range value keeps save off; lowering a retention asks in
    the app's dialog (cancel sends nothing), then the new TTL and
    "applying…" show; raising one asks nothing; and a TTL the api could
    not set shows the server's reason, the table as not applied, and
    save offered again.

Every spec but 36 runs with the live stream switched off
(`storageState` in `playwright.config.ts` sets `flowscope.stream` to
`off` in localStorage), so the app polls. `page.route` does not see a
WebSocket: with the stream on, the stack's real data would be written
over a spec's stubbed answers. A new spec about the stream turns it on
the way 36 does.

Tests 4, 5, and 7's click-through path are skipped when the stack
is empty (no exporters / no alerts). Synthetic flow injection is
deferred to a follow-up task.

## Selectors

All assertions use `data-testid` attributes. **Never** select by
visible text or CSS class — both churn frequently. If a test needs
a new anchor point, add a `data-testid` to the component in the
same PR.
