# meshqual

Map of MeshCore link quality. A Go backend (`relayd`) ingests packets published
by MeshCore observers over MQTT, and a Vue 3 + MapLibre frontend draws the links
coloured by SNR, with the last frames received on each link.

```
observers ──MQTT──▶ relayd ──┬── in-memory link table ──▶ /api/links (GeoJSON)
                             ├── TimescaleDB ───────────▶ /api/links/{a}/{b}/history
                             └── SSE ───────────────────▶ /api/stream
```

## Quick start

```bash
cp .env.example .env    # set POSTGRES_PASSWORD
make up                 # TimescaleDB, mosquitto, relayd, web (Caddy)
```

The map is served on http://localhost:9090. `make logs` follows the backend,
`make down` stops everything.

## Development

```bash
make dev                              # backend on :8080, no database, no broker
cd frontend && npm install && npm run dev   # http://localhost:5173
```

The Vite dev server proxies `/api` to `MESHQUAL_API_URL` (default
`http://localhost:8080`).

To work without a live broker, replay a capture of MQTT messages (one
`{"topic": ..., "payload": ...}` object per line):

```bash
cd backend && MESHQUAL_REPLAY_FILE=../capture.ndjson go run ./cmd/relayd
```

## Configuration

`relayd` reads the JSON file given by `-config` or `MESHQUAL_CONFIG`
(see [backend/config.example.json](backend/config.example.json)), then applies
these environment overrides:

| Variable | Purpose |
|---|---|
| `MESHQUAL_DSN` | PostgreSQL/TimescaleDB DSN. Empty means in-memory only. |
| `MESHQUAL_ADDR` | Listen address (default `:8080`) |
| `MESHQUAL_LOG_LEVEL` | `debug`, `info`, `warn`, `error` |
| `MESHQUAL_CORS_ORIGINS` | Comma-separated allowed origins |
| `MESHQUAL_REPLAY_FILE` | NDJSON file to replay as an extra source |
| `MESHQUAL_MQTT_<ID>_URL` / `_USERNAME` / `_PASSWORD` | Override a source's broker settings. `<ID>` is the source `id` in upper case. |
| `MESHQUAL_MQTT_<ID>_ENABLED` | `false` skips the source (e.g. `MESHQUAL_MQTT_COMCHAN_ENABLED=false` to use only the local broker) |

Frontend variables are read at build time, from `.env` by `docker compose build
web`. Rebuild the image after changing them.

| Variable | Purpose |
|---|---|
| `VITE_API_BASE` | API origin without `/api`, e.g. `https://api.example.org`. Empty means same origin (Caddy proxies `/api` to relayd). When set, add the frontend origin to `MESHQUAL_CORS_ORIGINS`. |
| `VITE_TILE_URL` | Raster tile URL template |
| `MESHQUAL_API_URL` | Proxy target for `/api` in `npm run dev` only |

### MQTT sources

Each entry in `sources` is one broker subscription:

```json
{ "id": "local", "brokerUrl": "mqtt://mosquitto:1884", "topics": ["meshcore/+/+/packets"] }
```

A source can also be turned off in the file with `"enabled": false`.

Supported schemes: `mqtt://`, `mqtts://`, `ws://`, `wss://`. Topics follow the
`meshcore/<IATA>/<observer key>/packets` convention used by
[meshcoretomqtt](https://github.com/Cisien/meshcoretomqtt).

Coverage depends entirely on the brokers you subscribe to:

- `mqtt.comchan.net` (in the example config) only carries Texas traffic.
- LetsMesh (`mqtt-eu-v1.letsmesh.net`, `mqtt-us-v1.letsmesh.net`) and similar
  brokers only allow reading with a subscriber account issued by their
  operators. Observer keys can publish but not subscribe.
- The bundled mosquitto (`local` source) receives whatever your own observers
  publish to it.

### Bundled broker

The bundled mosquitto ([deploy/mosquitto/](deploy/mosquitto/)) requires an
account for every client. Any account may publish under `meshcore/`; only
`relayd` may read.

```bash
make up                        # creates an empty deploy/mosquitto/passwd on first run
make mqtt-user NAME=relayd     # then set MESHQUAL_MQTT_LOCAL_USERNAME/_PASSWORD in .env
make mqtt-user NAME=alice      # one account per contributor
docker compose up -d relayd    # reload relayd with its credentials
```

It listens on `1884` (plain MQTT, credentials in clear text: keep it on your
network) and on `127.0.0.1:9001` (WebSocket) for a TLS reverse proxy; set
`MQTT_WS_BIND` and `MQTT_WS_PORT` in `.env` to change that address and port; see
[deploy/nginx-mqtt.conf](deploy/nginx-mqtt.conf). Observers then use
`wss://<host>:443/mqtt` with their account, for example on the observer
firmware:

```
set mqtt3.preset custom
set mqtt3.server wss://mqtt.example.org:443/mqtt
set mqtt3.username alice
set mqtt3.password <password>
```

Accounts are not tied to a node key, so an account holder could publish as any
observer. This is a test setup, not an open service.

## How links are built

The `path` field of a MeshCore packet only holds routing hashes, no signal data.
The SNR reported by an observer therefore only describes the last hop. Links come
in three kinds:

| `kind` | Source | SNR |
|---|---|---|
| `measured` | last hop → observer | measured by the observer |
| `trace` | `TRACE` packets, each repeater appends its SNR | per hop |
| `topology` | two adjacent hops in an observed path | none (drawn dashed grey) |

A hop whose hash matches several known nodes is settled before giving up.
Only nodes heard in the last 7 days compete (a node gone, or a ghost left by a
corrupted advert before signatures were checked, shares the leading bytes of a
real key). Between live candidates, the one within one radio hop (`maxHopKm`)
of the path's known neighbours wins: the hops either side, the originator of an
advert, the observer for a flood's last hop. A hop two candidates still fit
creates no link. Every broker feeds one resolver, so a 2-byte hash is shared
somewhere in the world for about one node in five: without this, those nodes
had no links. A link is only drawn when both ends have advertised a position.

Who sent the copy an observer heard depends on the routing. A flood packet's
path lists the relays so far, so the last hash is the transmitter. A direct
packet's path is the route still ahead: each relay strips its own hash before
sending it on, so the last hash is the relay before the destination, not the
transmitter. The transmitter is the first hop of the copy before: the same
packet (same packet hash), one hop longer, with the heard path as its tail.
relayd keeps the copies of each direct packet for two minutes and pins the SNR
on transmitter → observer only when some observer heard that earlier copy;
otherwise the value is dropped rather than put on the wrong link. The route
ahead was learnt earlier, possibly days ago: its hops have relayed nothing
yet, so they get no sign of life and no topology link from it.

Earlier versions put a direct copy's SNR on the last hash. At the first start
with this fix, relayd moves the stored samples it can to the right pair, from
the archived receptions (`observations`, from v1.2.0 on), and leaves the others
as they were (`maintenance` table, `direct-route-snr-v1`).

SNR is kept per direction of transmission (A → B is what B measured hearing A).
A link's colour is the weaker direction's median; directions are never pooled,
so a strong one cannot hide a failing one. With a single observer the measured
direction is usually the only one. Below `minDirectionSamples` (default 3)
values in a direction the result is marked as low confidence and no asymmetry is
computed. The map's **Par sens** view draws one lane per direction instead, and
can show unbalanced links only ("déséquilibré"): both directions measured,
medians at least `asymmetryThresholdDb` (default 6 dB) apart. The **Fonctionnel** view keeps the links
measured both ways whose weaker direction is at least -5 dB, and the busy
ones, measured or not: heard in at least `busyMinHours` of the last 24 clock
hours (default 20) with at least `busyMinSamples` samples (default 24). A route
the mesh uses every hour works, whatever its SNR says or does not say; busy
topology links stay dashed. relayd keeps each link's samples per clock hour and
restores them from `link_samples` at start-up.

A link leaves the map once it has not been heard for `liveWindow` (default
24 h), unless it still holds a signal measurement: SNR and RSSI values are kept
for `measureRetention` (default 14 days), because signal between two repeaters
only comes from occasional traces. Links are drawn at a fixed opacity whatever
the age of their measurement; the link panel says how old it is.

Nodes not heard for `nodeMaxAge` (default 48 h) leave the map. The legend's
**Actifs depuis** (1, 6, 24 or 48 h, kept per browser) narrows that in the
browser: a node stays if it showed life within the window, a link if traffic
crossed it within the window between two such nodes. A measurement alone no
longer keeps a link on the map past the window; the link panel keeps its
history. The node panel lists the neighbours outside the window greyed, and
says when the node last advertised and last relayed: a node can relay for days
after its last advert. A node is heard
when it adverts, relays in a path that names it unambiguously, or observes.

A node's default region is read from its flood adverts. Scoped adverts only
carry a 2-byte code keyed by the region name, so relayd names the region by
trying candidates: `regionNames` (defaults: common French names such as `eu`,
`fr`, `fr-bre`, `fr-35`, `bzh`, regions and departments), plus any listed in
`MESHQUAL_REGION_NAMES` (comma-separated). Private (`$`) regions cannot be named.

Adverts carry the sender's clock. relayd compares it with its own when an
advert first arrives, and the map puts a clock beside nodes more than
`clockOffsetMax` (default 10 min) off. Peers drop an advert older than the last
one they kept from a node, so a clock set back (a reboot without RTC) leaves the
node unheard. With a companion connected, the node panel can set a late clock
(`time <now>`); the firmware refuses to move a clock back.

An observer (publishing to our brokers, or named "OBS" / "Observer") that no
path has named as a relay for `relayWindow` (default 48 h) is listen-only: its
repeat is off, so it is drawn as a diamond and its links stay off the map and
out of the backbone analysis. Adverts do not say whether repeat is on, so this
is only known from paths.
It stays known to the server, which still needs it to read paths.

Links longer than `maxHopKm` (default 300 km) are dropped as path-hash collisions
between distant meshes, at ingest and again when served (an end may get its
position only later). Path hashes narrower than `minPathHashBytes` (default 2)
are not attributed at all: with many known nodes, a 1-byte hash matching a
single one is as likely an unknown relay sharing its byte.

An observation delivered twice (same observer, direction and radio frame,
path included, within a minute) is dropped: that is one reception reaching
relayd by two ways, such as an observer publishing to two brokers bridged into
ours. `/api/health` counts them under `pipeline.duplicates`.

SNR colour thresholds (`-9 / -5 / 5` dB) are served by `/api/config`.

## Altitude and line of sight

- The **Calques** button under the zoom controls toggles an **Altitude** layer:
  elevation as a thermal colour ramp (dark blue low, red high) under the links.
  The ramp is stretched to the altitudes in view each time the map moves, with
  the range shown beside the button. Elevation comes from the AWS Open Data
  [Terrain Tiles](https://registry.opendata.aws/terrain-tiles/) (worldwide,
  keyless), drawn by the browser.
- The link panel ends with a foldable **Ligne de vue** section (France only,
  IGN Géoplateforme, free and keyless): the ground profile between the two
  nodes, the straight line between antennas, the earth's bulge (k = 4/3) and
  the first Fresnel zone, with a verdict (clear when 60% of the zone is free). relayd fetches the profile from the IGN
  `elevationLine` service and caches it. Settings: `losAltimetryUrl` (empty
  disables it), `losResource`, `losFreqMHz` (869.525), `losAntennaM` (10 m,
  assumed at every node). The model is bare ground, without buildings or trees.

## Where to put a node

The target button under **Calques** proposes sites for new repeaters in the
current view (150 km wide at most), computed in the browser.

- Only reliable links hold the network together: traces and measurements at
  −5 dB or better, and topology links under 25 km. A zone joined to the rest by
  unstable links only counts as cut off. Brocéliande, held to Rennes at −6 to
  −12 dB over 30 to 50 km, is one such zone.
- Zones come first. Each gets the shortest chain of new sites, 1 to 3 in a row,
  over the high points of the view, picking the strongest among the shortest.
  Cut nodes come next: nodes that five or more others depend on alone. A site
  counts only if it backs one up fully.
- Candidate sites are the high points of the view, read from the Terrain Tiles
  elevation. For each one, links are predicted over the bare-earth profile:
  free-space loss, plus a single knife-edge for the worst obstacle, with
  k = 4/3. The SNR uses a fixed 120 dB reference and is not calibrated on the
  measured links yet, so a predicted link must clear the bar by 3 dB.
- Sites are added only while they resolve something, and a site the others
  made redundant is dropped. Nodes with no link at all are left out, because no
  link is no proof of isolation.
- Proposed sites are drawn with a turning yellow and black ring, each with its
  most useful predicted links. The panel lists every zone with the best link it
  has with the network today.

## Following a packet

Paste a packet hash in full (16 hex digits) into the search field: the map
draws the way that packet went and fades the rest.

The hash is the firmware's own (`Packet::calculatePacketHash`: SHA-256 of the
payload type, `path_len` for a TRACE, and the payload, cut to 8 bytes). It
leaves the path out, so every copy of a packet has the same hash whichever
relays carried it, and it is the hash MQTT observers publish next to the frame.

Every reception is archived in `observations` with that hash (30 days, see
`002_policies.sql`). A lookup covers the last 7 days, the part not yet
compressed. Each flood reception names its relays in order, from the
originator (known for adverts) to the observer; together they draw a tree. A
hop no known node answers to, or that several do, is a dashed line between
the nodes on either side. A direct reception carries the route still ahead, as
each relay strips itself off: only its observer is drawn. Packets received
before this archive existed cannot be found.

## Attack monitor

Type `ATTACK_MONITOR` in the search field (again to leave). relayd evaluates
rules every 3 minutes over the recent receptions and adverts
(`internal/watch`); each alert frames its zone with a green scope reticle.
Hover: rule and severity. Click: facts, nodes, packets (open in the packet
tracker). An alert is an anomaly, not proof: a broken node trips most rules.

| Rule | Flags |
|---|---|
| A1 Rejeu | 3+ packets heard again over 2 min after their first copy (two observers, or one that heard both), through one entry |
| A3 Rejeu d'annonce | 3+ adverts, timed right when first sent, back on the air over an hour later through a relay that had already passed them (or none). A node without RTC repeats its adverts after each boot, and a companion sharing a contact sends its advert again: neither counts, nor does a relay letting old packets go late (on every late copy, on none of the first ones) |
| B1 Inondation | an entry point at 5× its usual rate, 60+ packets in 10 min |
| B2 Tempête d'annonces | 12+ adverts of one node in an hour |
| B3 Rafale vers une cible | 40+ requests or private messages to one destination in 10 min |
| B4 Sauts excessifs | floods heard after 30+ hops |
| B5 Brouillage possible | 2+ observers within 30 km, alive (a live status in the last 5 min), whose radio reception counter (`stats.packets_received`) has not moved for 15 min where it usually climbs 20+/h |
| B6 Chemin forgé | 8+ packets of one kind in 30 min, a quarter of that kind or more, whose first hops cannot be true: a relay met twice, a hop over 250 km, or a relay that is a reliable observer and never reported the packet. The clues must name 4+ unrelated relays (one misplaced node is not a forgery). 2-byte hashes and up |
| B7 Saturation | one kind of traffic (payload type, channel) at 3× its usual peak over the whole network, 40+ packets in 10 min. The usual peak is the 95th percentile of the 10-min counts, from 26 h to 2 h ago; needs 6 h of history |
| C1 Nom usurpé | a new signed key taking the exact name of an established node of the same kind within 30 km, both on the air together: the original heard 1 h+ after the newcomer appeared, both within 24 h (a replacement is not flagged; firmware default names ignored) |
| C2 Clé clonée | one key's advertised position flipping back and forth, A → B → A, each jump 20+ km at 250+ km/h (one alert, a reticle on each place; a single jump is an owner moving the node or a GPS glitch) |
| C3 Afflux de nœuds | 10+ new nodes within ~25 km in an hour, or 20+ anywhere that came in through one relay (nodes brought by an observer that just joined do not count) |
| D1 Hash squatté | a new signed key on an established repeater's path hash of 2+ bytes, within 30 km, both on the air together as for C1 (1-byte hashes collide routinely: ignored) |
| D2 Collision de hash | active relays within 15 km, both known on 1-byte path hashes, on the same byte (not an attack: hops through them cannot be told apart) |
| D4 Redémarrages répétés | a node's clock set back by over an hour, 3+ times in a day |
| E1 Mot de passe forcé | 10+ anonymous login requests to one destination in 10 min |
| E2 Cartographie active | 40+ traces or discovery requests from one entry point in 10 min |
| F1 Observateur douteux | an observer with a busy neighbour within 25 km, whose floods of 3+ hops others confirm under 5 % |
| F2 Annonce falsifiée | a known node's key with a bad signature, claiming a name or a position (1+ km) that node never signed, the same claim sent twice. Bit errors never say the same thing twice |

B6, B7 and the network-wide C3 are placed on the relay nearest to the sender:
of those at least half the packets went through, the one met earliest, forged
hops left out. A sender whose made-up hops never change may be placed on one of them.

Every alert fits in 60 km; one that would not is dropped. Below zoom 7 an
alert is a screen-size reticle. A newcomer counts only once it has sent a
signed advert: before signatures were checked, corrupted adverts left ghost
nodes (a near-copy of a real key, a garbled name) that look like squatters.

Adverts are verified at ingest: a forged one moves and renames nothing, it is
only counted (`forgedAdverts` in `/api/health`) and kept as evidence. The
monitor needs the database. It reads `observations` (now with each payload's
cleartext header and a scoped flood's transport code), the `adverts` history
(010), and observers' `meshcore/+/+/status` messages, subscribed with the
packets.

## Traces from a companion

The map's **Trace** button (under the zoom controls) connects a MeshCore
companion radio to the browser over Bluetooth or USB. Once connected, clicking
nodes builds a path in order, starting from a neighbour of the companion, and
**Lancer la trace** sends a TRACE packet along it and back (`A B C` goes out as
`A B C B A`), so every link on the path is measured in both directions. The legs
play the live-packet animation, and the panel shows OK with the SNR of each hop,
or KO when nothing came back.

**Automatique** does it on its own: it asks the repeaters in direct range to
answer (MeshCore node discovery, which gives the companion ↔ repeater link both
ways), then plans round trips from them along known links to the links that
lack measurements (never measured, one way only, few values, or older than two
days), up to 1–3 hops further. It picks, one at a time, the trace filling the
most gaps, and sends them one after the other with a pause between each.
Listen-only observers are left out (see below).

- Chrome or Edge (desktop or Android), over HTTPS or localhost: Safari and
  Firefox have neither Web Bluetooth nor Web Serial.
- Paths use 2-byte hashes, which repeaters read from firmware v1.11.
- Observers hear only part of a trace (each retransmission carries the SNR of
  the hops before it), while the companion gets every hop. With
  `MESHQUAL_SUBMIT_TOKEN` set on the server, the panel asks for that token once
  and then sends each returned trace and each discovery to
  `POST /api/measurements`, so the map gets every hop, including the
  companion's own link. relayd checks the nodes, the hop length and the SNR
  range, rate-limits, and counts each hop of a trace once, whether an observer
  or the companion reported it. Without the token, only what observers hear
  reaches the map.

## API

| Route | Description |
|---|---|
| `GET /api/links?bbox=&kind=&minSamples=&limit=` | Links as a GeoJSON `FeatureCollection` |
| `GET /api/nodes?bbox=` | Nodes as GeoJSON points |
| `GET /api/links/{a}/{b}` | Aggregated link state |
| `GET /api/links/{a}/{b}/frames?limit=10` | Last frames on the link |
| `GET /api/links/{a}/{b}/history?window=24h&bucket=1h` | SNR time series (requires TimescaleDB) |
| `GET /api/links/{a}/{b}/profile` | Line of sight over the IGN ground profile |
| `POST /api/measurements` | Companion measurements from the trace panel (`Authorization: Bearer <MESHQUAL_SUBMIT_TOKEN>`) |
| `GET /api/packets/{hash}` | Every reception of one packet in the last 7 days, hops named |
| `GET /api/alerts` | Attack monitor: current alerts and rule catalog |
| `GET /api/stream?link=A:B` | SSE: `links:changed`, `frame` |
| `GET /api/config` | SNR thresholds and refresh settings |
| `GET /api/health` | Source and pipeline status |

## Tests

```bash
make test    # go test -race, then vue-tsc and vitest
make lint
```

## Known limitations

- Advert signatures are decoded but not verified.
- `TRACE` packets are rare in passive observation, so most links are `measured`
  or `topology`.
