<h1 align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset=".github/assets/panda-connect-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset=".github/assets/panda-connect-light.svg">
    <img alt="Panda Connect" src=".github/assets/panda-connect-light.svg" width="432" height="104">
  </picture>
</h1>

Panda Connect is a local Bambu Lab printer driver for the self-hosted
[Prusa Connect](https://github.com/prusa3d/prusa-connect) server.
It connects directly over MQTT with TLS. You don't need a Bambu account, a cloud
connection, the Bambu Connect app, or a local Prusa Connect checkout. The
`panda-connect` connector selects a profile from the printer's reported identity.

## Printer support

| Model | What we've verified |
| --- | --- |
| H3C (`01.01.03.00`) | Live monitoring, PrintTool and AMS 3H inventory, FTPS browsing, and H.264 video over WebRTC. The live API returned control descriptors and rejected invalid inputs. Valid controls, uploads, and print starts have only been tested with a printer fake. |
| A1 mini (`01.07.02.00`) and P2S (`01.02.00.00`) | Read-only monitoring tested with fakes. The firmware versions come from fixtures. |
| X1 Carbon (`01.12.01.00`) | Live monitoring on stock Prusa Connect `0.1.0-beta.4` with two AMS units. Opt-in [root browsing and file previews](#x1-carbon-storage-and-previews) since `0.1.2`; `0.1.3` handles missing cards. `0.2.0` adds the Panda Connect browser; `0.3.0` adds an [on-demand camera](#x1-carbon-live-camera); `0.4.0` integrates it with **Cameras** and **Now**; `0.5.0` adds [uploads](#x1-carbon-uploads); `0.6.0` adds [active job controls](#x1-carbon-job-controls); `0.7.0` adds [reviewed print starts](#x1-carbon-print-dispatch). All are off by default. |
| A1, A2L, P1P, P1S, X1, X1E, X2D, H2S, H2D, H2D Pro, H2C | Read-only profiles with synthetic handshake coverage. Monitoring is unverified. |

In the in-process driver, read-only profiles report printer state, nozzle and
bed readings, and error codes when available. They expose only status refresh.
Controls, inventory, files, print dispatch, and video are H3C-only there.

On the H3C you can also see nozzle diameter, chamber readings, job progress and
remaining time, layer counts, and HMS errors. The driver reports a nominal build
volume of [330 × 320 × 325 mm](https://bambulab.com/en-us/h3c/specs), plus chamber
target and light state when the printer reports them. The nine PrintTool home
IDs (`0` through `8`) are distinct from physical AMS slots. A head's child ID
`{home}.0` is a host tool ID; `ams:32:{slot}` identifies the physical slot.
Panda Connect does not infer a link when the printer omits it.

Bambu's LAN protocol is not a stable, officially supported third-party API.
Other firmware versions still need testing. The [Bambu Studio source at
`8e524a39d4c4`](https://github.com/bambulab/BambuStudio/tree/8e524a39d4c4cd0541801c1c46d2f77debb0bf1d)
is a useful reference, but machine presets don't establish MQTT identities or
which local features work on a given model.

## Run locally with Docker Compose

You need Docker with Compose v2 and internet access for the first build. Enable
**LAN-only Mode** on the printer. For H3C controls, also enable **Developer
Mode**. For read-only testing, start with Developer Mode off.

1. Copy the example environment and make a private directory for the access code:

   ```sh
   cp .env.example .env
   mkdir -p .secrets
   chmod 700 .secrets
   ```

2. Set `BAMBU_ADDRESS` and `BAMBU_SERIAL` in `.env`. Put the printer's access
   code on one line in `.secrets/access_code`. Do not put it in `.env`, a URL,
   Compose YAML or source code. Both `.env` and `.secrets/` are ignored by Git
   and excluded from the Docker build context.

   Compose mounts the file as a secret for UID 10001. On Linux, file-backed
   Compose secrets retain host file permissions: the file must be readable by
   that UID (for example mode `0644` inside the private `0700` directory).
   Do not use `0600` owned by a different UID, or the container cannot read it.

3. Enroll the TLS certificate from a trusted local network. With Go 1.27.5 or
   newer on the host:

   ```sh
   go run ./cmd/panda-connect-probe \
     -address 192.168.1.100:8883 -inspect-certificate
   ```

   This command sends no credentials or MQTT requests. It displays the offered
   certificate, **without authenticating it**. Confirm that the address belongs
   to your printer, verify the fingerprint through a trusted connection, and put
   the displayed SHA-256 value in `.env` as `BAMBU_TLS_FINGERPRINT`.

   Without host Go, build the image first, then inspect the certificate:

   ```sh
   docker compose build
   docker compose run --rm --no-deps --entrypoint /usr/local/bin/panda-connect-probe \
     prusa-connect -address 192.168.1.100:8883 -inspect-certificate
   ```

4. Start the server:

   ```sh
   docker compose up --build -d --wait
   docker compose logs --tail=50 prusa-connect
   ```

5. Open **http://localhost:8081**. The printer is added automatically on the
   first start. Change `PANDA_CONNECT_PORT` in `.env` if the port is occupied.

**This is a local development setup without login.** The published port binds
to `127.0.0.1`, not the LAN. Do not expose it through a public port, tunnel or
reverse proxy without configuring Prusa Connect authentication. Containers on
the Compose network can also reach this development API.

### Data and configuration

The `panda-connect-data` volume holds the server configuration, authorization
database, printer identity, endpoints, and job history. Compose uses `.env` to
set up the initial printer on first start. To change a saved address, serial, or
TLS pin, use `/api/v1/connector-endpoints` instead of editing `.env`. See the
running server's `/docs` for the API schema and version headers.

To rotate an access code, update `.secrets/access_code` and force-recreate the
container so Docker rebinds the secret file:

```sh
docker compose up -d --force-recreate --wait
```

Stop without deleting records:

```sh
docker compose down
```

Do not add `--volumes` unless you intend to delete the deployment's saved data.

### Upgrading from PandaLink

The renamed Compose project uses a new volume by default. To keep your saved
configuration and history, stop the old server with
`docker compose -p pandalink stop prusa-connect` (use your old project name if
you customized it). Create `compose.override.yaml` before starting the new server:

```yaml
volumes:
  panda-connect-data:
    external: true
    name: pandalink_pandalink-data
```

Use the actual volume name if it differs. Existing `pandalink` connector and
camera IDs still work. Rename `PANDALINK_PORT` to `PANDA_CONNECT_PORT` in `.env`
and `PANDALINK_URL` to `PANDA_CONNECT_URL` if you set it for the smoke check.

## Check the connection

Install [Task](https://taskfile.dev/installation/) for the commands below.

| Command | What it checks |
| --- | --- |
| `task probe` | Normalized telemetry from the running container |
| `task smoke` | Frontend assets, live state, and a read-only status refresh |
| `task acceptance` | On an H3C with an AMS 3H, also checks control descriptors, invalid input rejections, and FTPS browsing |

The smoke check needs Python 3. It defaults to `http://127.0.0.1:8081`; set
`PANDA_CONNECT_URL=http://127.0.0.1:PORT` if you changed the port.

For a read-only model, run `python3 scripts/smoke.py --require-model P2S`,
replacing `P2S` with your model. Compare the dashboard with the printer while
idle and during a print that's already running. Check that the device and any
reported job IDs survive a reconnect, and that controls and files aren't offered.
Repeat after firmware updates. If you share logs, remove device and job IDs,
serials, private addresses, access codes, and job names. Include the model,
firmware, LAN settings, and attached accessories.

An informational `no_capability_profile` issue is expected. Check
`GET /api/v1/devices/{id}/capabilities` for the commands and arguments actually
available to the device; the host's authorization verb list is broader.

### Read-only identity capture

To inspect an unprofiled printer's `get_version` and `pushall` replies without
relaxing model validation in the driver, run `cmd/panda-connect-probe` with
`-capture-identity`:

```sh
go run ./cmd/panda-connect-probe \
  -address $BAMBU_ADDRESS \
  -serial $BAMBU_SERIAL \
  -access-code-file .secrets/access_code \
  -tls-fingerprint $BAMBU_TLS_FINGERPRINT \
  -capture-identity \
  -capture-file .secrets/capture.jsonl \
  -duration 1m \
  -capture-max-bytes 4194304
```

- `-capture-identity` accepts unknown `ota.product_name` values while keeping
  exact SHA-256 `-tls-fingerprint` pinning (no `ca_file` or unverified TLS),
  single-`ota` serial verification, and only `info.get_version` followed by a
  single `pushing.pushall`.
- `-inspect-certificate` cannot be combined with `-capture-identity`;
  `-capture-file` and `-capture-max-bytes` require `-capture-identity`.
- `-duration` must be greater than `0` and at most `10m`. `-capture-max-bytes`
  defaults to `4194304` (4 MiB) and must be between `1` and `16777216` (16 MiB).
  Individual MQTT frames are capped at 256 KiB and the receive queue at 16
  frames.
- `-capture-file` must be a direct child `<existing-parent>/.secrets/<filename>`
  with no `..` traversal or symlinks. The `.secrets` directory must be private
  (mode `0700`; created `0700` if missing), and the file is created exclusively
  (`O_EXCL`, mode `0600`). Inside a Git work tree, `git check-ignore -q` must
  confirm the file is ignored; capture fails closed if `git` is missing.
- The file is JSONL (schema version 1): a `meta` line followed by `frame` lines
  starting with the verified `get_version` reply (`seq: 1`). Stdout prints only
  a non-sensitive summary with counts, bytes, and `stop_reason` (`duration` or
  `size_limit`), never credentials, serials, raw frames, or printer strings.
- Pressing Ctrl-C (`SIGINT`) cancels immediately with `context.Canceled` rather
  than reporting a handshake timeout. Canceling or failing before `meta` and the
  verified `get_version` frame are written removes the newly created file; after
  that point, already-written valid JSONL lines are synced and kept. Redact raw
  captures in `.secrets/` before copying anything into `testdata/`.

## Out-of-process X1C monitor module (Prusa Connect v0.1.0-beta.4)

`cmd/panda-connect-module` packages a Bambu Lab X1 Carbon monitor with optional
storage, camera and job controls as an external `kind: driver` module over
`sdk/driverwire` and `sdk/routesapi` for
stock Prusa Connect `v0.1.0-beta.4` (`go 1.27.5`, SDK `v0.1.0-beta.4`). It is
separate from the in-process H3C-capable driver and custom `server/` build.

### X1 Carbon status

**Live monitoring.** The Linux ARM64 module runs on stock Prusa Connect Local
`0.1.0-beta.4`. The X1 Carbon used for live testing ran firmware `01.12.01.00`
in **LAN-only mode** with two AMS units. Live checks confirmed all eight AMS
slots, nozzle, bed and chamber temperatures, print progress
and a switch from A2 to B2. Connect reported a pause during a filament feed
fault. A fresh observer joined after the operator cleared the fault and resumed
the print, then reported completion. The resume itself was not observed.

With a simulated printer, the same stock server retained one job through a
disconnect while paused and server restarts during printing and after completion.
The repository includes reduced synthetic fixtures for the driver replay tests,
not raw captures or a stock server installation.

By default the module only monitors the printer and refreshes status. Uploading
a slice never starts a print. The optional controls apply only to an existing
job. Starting a print requires a separate opt-in and review. There is no
automatic filament accounting. AMS material readings
are not spool assignments. Stock beta.4 uses the module's baseline directly, so the
UI can report that no capability profile matched even while monitoring works.

### X1 Carbon storage and previews

**Off by default.** Module `0.1.1` is monitoring-only: its storage firmware table is empty.
Starting with `0.1.2`, set the module option `read_only_storage` to `true` and reconnect to opt in.
Both reads (`send_info` and `send_file_info`) require a matching X1 Carbon identity on exactly
`01.12.01.00`, an approved leaf fingerprint and a connect profile granting both reads. CA-only endpoints
and every other firmware remain monitoring-only.

The `sdcard` mount exposes only regular, non-hidden `.gcode.3mf` files directly under `/` (case-insensitive
suffix). No subdirectories, including `cache`, or other files are accessible, even by direct path. A request
for `sdcard/model.gcode.3mf`, for example, must match the exact spelling of one unambiguous root entry in a
fresh `LIST /`. The reader rejects links, special files, unsafe names and case collisions. Discovery and
directory browsing never issue `RETR`. Browsing alone enables neither uploads nor print actions.

**Stock beta.4 advertising limitation.** The module manifest and dialect declare both reads so that an
eligible session can be granted them. Stock Prusa Connect `0.1.0-beta.4` applies a module's whole declared
baseline to every session instead of the narrower per-printer set, so its API advertises `send_info` and
`send_file_info` for every X1 Carbon, including with storage off. The driver still enforces eligibility: an
ineligible session has no file interface, its storage requests are refused with `CAPABILITY_NOT_SUPPORTED`
and no FTPS connection is made. This is tracked in
[prusa3d/prusa-connect#247](https://github.com/prusa3d/prusa-connect/issues/247).

**Live probe on `01.12.01.00` (LAN-only).** The standalone probe verified the pinned certificate, TLS 1.2,
`PROT P`, EPSV and TLS session resumption, `LIST /`, and a bounded `RETR` of one 65,091-byte root
`.gcode.3mf` slice. It validated a 512 × 512 `Metadata/plate_1.png` in memory. This verifies access to one
file, not permission to expose the entire root. The finished job reported an internal plate G-code path,
not an archive path. A matching plate number alone cannot identify the job's archive.

The reader opens implicit FTPS on the MQTT host's port 990 only on demand. It requires the approved
certificate before login, private passive data connections to the control peer and TLS session resumption.
Each operation has a 10-second deadline. Listings are limited to 1,000 entries and 256 KiB before filtering,
and serialized replies to 768 KiB including base64.

**Card detection (`0.1.3`).** On `01.12.01.00`, a fresh boolean `print.sdcard: false` hides the mount,
blocks FTPS and interrupts pending reads. An explicit `true` allows probing again; it does not guarantee
that storage is readable. A delta without the field does not renew or clear the last report. If a negative
report expires after `stale_after`, storage is unavailable until a status refresh or another card report.
An unknown value (including a full report without the field) falls back to FTPS. A successful empty
listing can still yield an empty mount; neither an empty listing nor an FTPS error proves absence.

A single-file request may retrieve up to 16 MiB of archive data in memory, checking the listed and actual
sizes. Only an unambiguous `Metadata/plate_N.png` is returned as a preview (512 KiB, one megapixel, 2,048
pixels per side). Invalid, missing, oversized or ambiguous pictures leave the file metadata without a preview.
Nothing is extracted to disk. **File previews are separate from reviewed job thumbnails.** Panda does not
infer archive paths from MQTT, so storage sessions publish no job path. The beta.4 printer file list shows
`.gcode.3mf` files as **Model only**. Panda Connect adds a separate browser; it does not change which files Connect considers
printable. The stock Modified column comes from the card's FTPS `LIST` timestamp, interpreted as UTC and
formatted in the browser's time zone. It is not a trustworthy upload or job timestamp.

#### Panda Connect browser

Install the single driver archive, then open **Panda Connect** in Connect Local's navigation. The page
is served by the stock host at `/m/com.github.aux.skaronator.panda-connect/files`. There is no second
extension, separate web server, pairing, or browser connection to the printer. The page uses the signed-in
user's Connect session. The host requires `operate` on the selected printer to browse files or request a
preview, even for a storage session that exposes no write surface. The module does not request that permission for itself.

**Layout (`0.8.0`).** Printer alerts appear directly below the printer name. During a print, look above the
file list for progress and available job controls. On a wide screen, search, sort and upload on the left;
the selected file and its print settings stay together on the right. On a phone, choose a file to open its
details and go back to the list to change files. Changing files or refreshing discards the review.

Selecting a file does not read the archive. Choose one of two actions:

- **Preview only** requests a picture after rechecking the selection against a fresh listing. The browser
  checks the response ETag against the size and modification time. This does not prepare a print.
- **Review print** reads and checks the slice, then shows its plate image and print settings in place.
  You don't need a preview first. A cached file preview never stands in for a missing review image.
  Only the separate **Start print** confirmation can send a start.

Connect may cache thumbnails on disk and cannot distinguish a replacement with the same path, size and
modification time (including an unknown time). A listing and a retrieval are separate operations.
[Uploads](#x1-carbon-uploads) and reviewed print dispatch require separate opt-ins. Browsing never starts a print.

**Verification.** The packaged `0.1.2` module passed isolated stock beta.4 API checks with fake MQTT and
FTPS peers, including a file preview, hidden-path refusals and zero writes. Disabled and unsupported
sessions made no FTPS connections. During a live upgrade from `0.1.1` to `0.1.2` with storage disabled,
Connect retained the same active job across a restart.

**Live module acceptance (2026-12-30).** After a successful print with heaters off and no alerts, the
packaged Linux ARM64 `0.1.2` driver ran in an isolated beta.4 SDK session against the pinned X1 Carbon.
Discovery returned one read-only mount. The root listing contained 19 eligible slices, no folders or
inline previews. A fresh session with storage disabled exposed no filesystem. In a separate opt-in session,
the client rechecked the approved path and size against a fresh listing, requested only that 65,091-byte
slice and decoded its 512 × 512 PNG preview in memory. The production monitor remained connected with
storage off. Do not enable job mapping on the strength of a filename or plate number alone.

**Supervised card removal and recovery (`01.12.01.00`).** The operator removed and reinstalled the card.
After each restart, the idle printer supplied a fresh full MQTT report. Without the card,
`sdcard` was `false` and `LIST /` succeeded with zero bytes. With the card reinstalled, `sdcard` was `true`
and `LIST /` returned 24 entries, of which the packaged driver exposed 19 eligible slices. Both checks used
pinned TLS and read only directory listings. This verifies recovery after restart, not hot removal or the
behavior of a blank card. Version `0.1.2` incorrectly advertised an empty mount without the card.

**Regression check (`0.1.3`).** On isolated stock beta.4 with a simulated printer, the same `false` report
returned zero mounts. Directory, direct file and preview requests returned `LISTING_REFUSED` without any
FTPS connection. A subsequent `true` report restored browsing and file previews in the same MQTT session.
After opting in on the live `0.1.3` installation, Connect reported one read-only `/sdcard` mount on the
current connection. No second physical card removal was tested. On beta.4, observing that mount requires
`observe`; forcing a refresh or listing files requires `operate` even though this driver cannot write files.
The read-only client received HTTP 403 for the live directory listing, so the 19-file count above is from
the isolated driver check, not a production API listing.

**Browser acceptance (`0.2.0`).** With a simulated X1C on stock beta.4, Chrome opened the packaged page,
listed and selected slices with zero `RETR`s, then displayed a synthetic PNG with one `RETR` on Preview.
After the live upgrade, the same print remained active. The signed-in Safari session showed 20 eligible
slices, search, sort and the Preview control, with no thumbnail requests. The live timestamp check read
only directory metadata: even the newest `LIST` date was several days behind the confirmed upload date.
The printer report supplied no usable clock reference. No offset correction is applied.

**Hardware verification is separate.** Only with explicit permission, use `panda-connect-probe -probe-storage`
with the existing `-address`, `-serial`, `-access-code-file` and `-tls-fingerprint` options, `-firmware` set
to the expected OTA version, and `-approved-slice` set to one owner-selected absolute FTPS slice path.
Use a printer that is `IDLE`, or `FINISH` after a successful print with its heaters switched off. A `FINISH`
report must arrive after the probe requests state and explicitly carry `mc_percent` 100, `mc_remaining_time` 0,
`bed_target_temper` 0, `nozzle_target_temper` 0, `print_error` 0 and an empty `hms` list; `err`, `ap_err`,
`mc_err` and `mc_print_error_code` must be zero if present. Anything else is refused. The probe verifies identity
and printer state over MQTT, lists only the path's ancestors, and reads that slice. Optionally supply
`-approved-job-report` with a private file containing one previously approved MQTT JSON frame (up to 256 KiB)
to compare its `print.gcode_file` with the slice. A basename match is not a verified path. The JSON report
omits credentials, printer identifiers, paths, listings and pictures.
Keep the command line private. Stop on pin mismatch; never enroll a new pin from the probe. A successful
probe does not enable the module. To roll back, set `read_only_storage` to `false` and reconnect; verify
that storage requests are refused and no FTPS connections are made. Stock beta.4 keeps advertising the reads.

### X1 Carbon uploads

**Experimental and off by default.** This sends a file to the SD card without
starting or queuing a print. Use the Panda Connect page: beta.4’s **Now** and
**Files** pickers accept `.gcode`, `.bgcode` and `.bbf`, not `.gcode.3mf`.

1. Set both module options `read_only_storage` and `allow_uploads` to `true`,
   then reconnect. To return to browsing only, disable `allow_uploads` and reconnect.
   A writable mount requires the same verified identity, certificate pin and exact
   firmware `01.12.01.00` as browsing, a literal private IPv4 address, an upload
   grant, fresh MQTT `print.sdcard: true` and an `IDLE`, `FINISHED` or
   [verified `STOPPED`](#after-a-stopped-print) printer.
   Do not infer access from `core.feature.file_upload`: stock beta.4 advertises
   the baseline even when uploads are disabled.
2. Sign in with printer `operate` access and access to read and write a compatible
   Connect storage. The page requires one unambiguous writable staging storage
   accepting `.3mf`. Choose one sliced `.gcode.3mf` of at most 16 MiB. Since
   `0.7.1`, you can also drop it onto Panda’s **Upload to SD card** panel if
   the browser does not open a chooser. Neither action starts a transfer. Use a new
   ASCII name of at most 128 bytes including the lowercase suffix. Do not let
   another client write to the card during the transfer.
3. Check the filename and printer, then choose **Upload**. The page uses the
   signed-in session to put a temporary copy on Connect storage, then sends it
   with the native non-sequential transfer API. Connect normally removes that
   copy on success. Failed or abandoned copies can remain for about an hour
   before the host sweeps them.

The driver checks the complete archive in memory before writing: ZIP paths,
regular entries, CRCs, 1,024 entries at most, 128 MiB expanded in total and
nonempty `[Content_Types].xml`, `_rels/.rels`, `3D/3dmodel.model` and a
`Metadata/plate_N.gcode`. This is a structural check, not a G-code safety check.
It checks the unfiltered root for name conflicts, stages under a random
`panda-<32 hex digits>.part` name, compares the staged bytes and rechecks
the listing before rename. It then verifies the published name, size and bytes.
The page requires a settled transfer receipt and a fresh directory match. It
also checks the transfer list for conflicting records. On beta.4 that list can
contain only active transfers, with no history of completed ones.

**Cancellation is best effort.** Closing a browser request does not stop a
beta.4 transfer. The page can request a stop only after identifying the exact
transfer. An interruption can leave a partial file or an already published file.
Inspect the SD card outside this browser if the result is uncertain: it hides
`.part` files, and an existing Panda staging file blocks further uploads.
There is no automatic retry or deletion on the printer. FTPS check and rename
are separate operations, not an exclusive create; a competing writer can race
them.

**Live verification (`0.5.0`, firmware `01.12.01.00`).** On stock beta.4, the
Panda page in Safari uploaded one small, uniquely named `.gcode.3mf` with an
empty model and comments only in the G-code. The driver verified the staged
bytes, renamed the file and verified the published bytes. The page reported
completion and showed the new file in a fresh listing. No print was queued or
started. This checks the single-writer success path, not hardware cancellation,
collision handling, large transfers or whether an archive will print.

The raw FTPS `LIST` time for that new file was more than four days behind
when interpreted as UTC. It matched the Connect metadata, not the deliberately
older source date. Treat it as a printer-reported value, not an upload time.
A separate, authorized cleanup verified the bytes again and removed only the
test file. The original set of visible slices was unchanged.

**Offline verification.** With a simulated X1C on network-isolated stock beta.4,
the packaged driver transferred a synthetic slice byte for byte, rejected a
name collision and refused an invalid archive. Stopping a transfer during
staging left a `.part` file, no destination and no rename. A second transfer
was refused while the partial file remained. The offline installer upgraded
from `0.4.0` and rolled back with uploads both disabled and enabled, preserving
browsing, live camera settings and a synthetic native camera binding.

### X1 Carbon print stages

The Panda page shows the stage reported by the printer and a history for the same job (`0.8.1`). Expand the
history to see up to 32 recent stage changes. Panda separately remembers whether the printer reported **vibration
compensation** (3), **bed surface scanning** (9), **first-layer inspection** (10) or **plate identification**
(11), even if those stages have scrolled out of the list. Scanning the bed is not inspecting the first layer.

From `0.8.2`, the current stage, key stages and history show a name and the original code, such as
**Waiting for bed temperature (54)**. The history reads from oldest to newest, with arrows between stages.
Names follow the
[Bambu Studio stage list](https://github.com/bambulab/BambuStudio/blob/37b8262fb69d520d4350a247476e72b22ea8a3bf/src/slic3r/GUI/DeviceManager.cpp#L137-L292).
Not all stages apply to the X1 Carbon. Unrecognized codes keep their number; unavailable values show as unknown.

Panda collects `print.stg_cur` from status messages in the module, not by sampling the page or camera. Brief
stages can be recorded while the page is closed. The `/bambu/stages` device state contains `job_id` (the
printer job ID), `current`, `recent`, `truncated` and `seen`. History can remain visible for an ended job
while the printer still identifies it. It resets on idle, reconnect or a change of job identity, including
a change to a known filename or job name. It is not a permanent Connect Jobs record. Stages can be missed,
particularly before the printer identifies the job. A reported stage is not proof of successful calibration,
inspection, extrusion or adhesion. No stage enables an action.

### X1 Carbon job controls

**Experimental and off by default.** Set the module option `allow_print_controls`
to `true` and reconnect. This requires a pinned X1 Carbon on `01.12.01.00`, a private
IPv4 endpoint and a host profile granting the controls and their arguments. It does
not require storage, uploads or camera access.

Use **Panda Connect** with permission to operate the printer. Check the printer and
job before confirming. Pause applies to a running job, resume to a paused one, and
cancel to either. **Cancel ends the print and loses its progress.** No temperature,
movement, start or queue commands are added.

**Use Panda Connect → Cancel print, not the stock Stop print button.** Type
`stop` in Panda's confirmation dialog. Stock beta.4 can display generic controls
even when the module option is off. Its buttons send no job ID, token or stop
confirmation. `core.validation/ARGUMENT_MISSING` means Connect rejected that
request before it reached the printer. It does **not** mean the print stopped.

The Panda page sends the job ID, a single-use token and, for cancel, `confirm=stop`
through the Connect command API. The token binds a request to the driver's
observation of a particular job and state in this connection. It is not a credential.
Refresh the page after sending a command to see the next available actions.
The token expires after two minutes; if the job or connection changes, refresh
and confirm again. Printer faults revoke the token. If the X1C pauses with
`07FF-8012` (AMS mapping failure), inspect the printer and use **Stop** on its
touchscreen to cancel. Do not retry or resume an unresolved mapping fault.

The driver requests a full status report before sending. It needs both a matching
printer acknowledgement and fresh, same-job telemetry before reporting success.
For cancel, the job must transition to `FAILED`, not `FINISH`. A clean report or
one with only `0300-400C` (task canceled) can confirm a matching stop. The code
alone does not prove which client stopped the job and never enables controls.
An isolated stock beta.4 host and Chrome exercised all three actions with a
simulated printer, including explicit cancel confirmation and stale-token rejection.

The printer protocol acts on the current job, not a supplied job ID. Software
checks cannot make the final check and printer action atomic. Do not operate the
printer from another client at the same time. If the outcome is uncertain, inspect
the printer before taking further action. Closing the page cannot undo a command.
Control behavior on physical hardware has not been verified.

### X1 Carbon health notices

On an X1 Carbon, `HMS 0C00-0100-0001-0004` means the **Micro Lidar lens** on
the toolhead may be dirty, not the chamber camera. Check the calibration plate
on the right of the bed. Let the printer cool and power it off before gently
wiping the lens to the left of the lidar fill light with a swab dampened with
isopropyl alcohol. See [Bambu's illustrated X1 guide](https://wiki.bambulab.com/en/x1/troubleshooting/hmscode/0C00_0100_0001_0004#operation-guide).

Starting with `0.7.8`, that notice alone does not prevent **Review print** or
**Start print** on an otherwise ready X1 Carbon (`01.12.01.00`) in `IDLE` or
`FINISHED`. The printer must report zero print error. The notice stays visible;
Panda does not clear it. Unknown, malformed or additional HMS entries still
block dispatch. Use the printer's touchscreen for codes Panda does not explain.

This exception does not apply to `STOPPED` or to pause, resume or cancel. Use
the touchscreen for active jobs with an alert. Monitor the spool and print in
person: progress does not prove filament is moving, and a jam may not raise HMS.

### After a stopped print

The X1 Carbon can keep reporting `FAILED` for the previous print after you
clear the fault on the touchscreen. The job stays failed in history. Starting
with `0.7.6`, Panda reports the **printer** as `STOPPED` when a full report
identifies that job, both heater targets are zero and the error fields and
HMS list are clear. An active fault or an incomplete report cannot establish
this state. The informational capability profile notice in Connect is unrelated.

`STOPPED` allows a new upload or print review under the usual checks. It
never resumes or retries the previous job. Check that the original problem is
resolved and remove any material from the bed before starting a new print.
Zero heater targets do not mean the nozzle or bed is cool.

### X1 Carbon print dispatch

**Experimental and off by default.** Only enable on
an access-controlled Connect Local server with sign-in **required**. In open mode
beta.4 assigns requests a configured user principal; a module cannot distinguish
that principal from the same signed-in user. Require trusted operators and supervise
at the printer. Enable `read_only_storage` and `allow_print_dispatch`, grant the
module its persistent data directory, and reconnect. The endpoint must be a pinned
private IPv4 X1 Carbon on `01.12.01.00`. Uploads and job controls are independent.

1. Select a root `.gcode.3mf` on the Panda page and choose **Review print**. This
   retrieves the whole file into memory. Check the printer, filename, SHA-256,
   size, plate, nozzle, materials and colors. Review does not start a job.
2. Select each loaded source explicitly. A1–A4 and B1–B4 are slots 0–7 in that
   order. The external spool is a separate single-filament choice only when the
   printer explicitly reports that feed and its material. Materials must match;
   verify colors and the actual spools yourself. No mapping is preselected.
3. Choose **Time lapse** (off), **Bed leveling** (on) and **Flow calibration**
   (off) for this print. Each review starts with these defaults. The printer
   decides whether it can run a requested calibration or record a time lapse
   for the slice. The fixed values are requests, not readings from the printer.
4. Verify the slice is trusted, the bed is clear, the correct plate is installed
   and the physical sources match. Confirm that the build plate is clear and
   ready, then choose **Start print** once. Changing a source or print option clears
   the confirmation. No checkbox, source selection or upload starts a print.

**Plate and printer settings (`0.8.1`).** Check the plate type in the review against the plate you installed.
Panda reads the reviewed plate's `Metadata/plate_N.json` from memory and reports a recognized `bed_type` as
optional `slice.bed_type`. This is a slicer hint, not a check of the G-code or physical plate. If unknown, check
in the slicer. Re-slice for a different plate: sending `bed_type: auto` does not rewrite temperatures or offsets,
and does not mean build plate detection is enabled.

Panda sends `vibration_cali: false` and `layer_inspect: false`. The slice can still contain a quick mechanical
check and first-layer scan instructions. The printer also has a separate first-layer inspection setting. Panda
neither reads nor changes that setting. Check the reported stages rather than assuming which checks ran.

**Plate thumbnails (`0.7.9`).** The Panda page shows the slicer's image of the
reviewed plate when available. It comes from the same bytes as the SHA-256 in
**Review print**, not from the file browser's preview cache. The image is a
visual aid, not proof of the toolpath or a photo of the build plate.

After a confirmed start, the same operator can see the image for the current
print or, when idle, the most recent print on the Panda page. A new confirmed
start replaces that page's image, even if the new job has none.

**Jobs and history (`0.8.3`).** In Connect's **Jobs** list, look in the **Panda**
column or open a job for a larger view. These are stock `job_column` and
`job_section` extensions. The built-in file icon can still be a placeholder:
Connect resolves it by printer file path and size, which can be reused by
another archive. Panda does not invent a file path, enable **Print again** or
read the SD card to fill in a missing image.

Panda can show up to eight recent reviewed images across all printers and
operators. Images stay in memory only. Panda stops serving them after 72 hours
and drops expired entries on the next lookup or confirmed start. The Jobs view
shares one request per refresh (`GET /jobs/plates` under the module namespace).
For each image Panda checks the signed-in operator who started the print, their
current permission to operate the printer, and both the Connect and printer
job IDs. It checks the current and last jobs, consulting up to 16 recent
ended jobs on that printer if needed. If a check fails, Panda leaves the
printer's images out of the response. Reconnecting or restarting makes old
images unavailable. A blank cell is normal for earlier prints, prints started
elsewhere and jobs without a verified image.

Since `0.7.7` the final start request must include all three boolean options.
Reload an older page before reviewing. The driver sends explicit on/off values
for leveling and flow, not the automatic mode (see [Bambu Studio's print settings](https://github.com/bambulab/BambuStudio/blob/613ba466542f049150998e17ebfb76cb03311863/src/slic3r/GUI/SelectMachine.cpp#L3822)).

Only single-plate, single-nozzle 0.4 mm slices are supported. Use the upload
filename and archive limits. The G-code member, model and slice metadata must
agree on one plate. Use an X1 Carbon profile (`BL-P001`) and consecutive used
filament IDs starting at 1. Export a separate single-plate project if necessary.
An explicitly blank model ID (observed in an offline OrcaSlicer 2.5.5 CLI export)
requires the exact stock X1 Carbon 0.4 nozzle project profile and matching
filament metadata. A missing or conflicting ID is refused.

The mapping preserves up to eight configured filament positions, including unused
trailing presets. Only used filaments need a selection. The single external spool
is encoded as `255/0`; `255/255` marks an unused position. Both have `-1` in
the legacy array. See the [Bambu Studio mapping builder](https://github.com/bambulab/BambuStudio/blob/613ba466542f049150998e17ebfb76cb03311863/src/slic3r/GUI/SelectMachine.cpp#L1647-L1778)
and [external slot selection](https://github.com/bambulab/BambuStudio/blob/613ba466542f049150998e17ebfb76cb03311863/src/slic3r/GUI/SelectMachine.cpp#L1862-L1881).

Sparse IDs, mixed feeds, reused slots, multi-plate projects and ambiguous source
metadata are refused. Checks do not prove G-code is safe or that the printer
will honor the settings. Do not swap the card or operate another client while
reviewing or starting. The final file read, permission check and MQTT command
cannot be made atomic on the printer.

The two authenticated dispatch routes require a user with permission to operate
this printer. They do not expose a generic `start_print` command, use a queue
or submit on upload. The two-minute, single-use review is tied to that user,
device, connection and printer evidence. Start rereads and hashes the file,
checks fresh status and the chosen sources, and durably reserves one attempt
before sending one `project_file`. Success requires a matching positive response,
a fresh running job with the unique subtask name and new job ID, and the matching
current job in Connect. This confirms job acceptance, not filament feeding or a
successful first layer. Stay at the printer through startup. This is a module
operation, not a core command record.

**Uncertain result? Do not retry.** Inspect the machine and Connect history.
Closing the page cannot undo the start. Missing confirmation leaves a persistent
block even on restart. Keep the module data with the installation and backups.
Do not delete or restore an older journal to bypass a block. Recovery requires
operator reconciliation; there is no automatic expiry or reset. The bounded
journal also refuses new attempts after 4,096 confirmations per printer.

The [X1C SD URL](https://github.com/greghesp/ha-bambulab/blob/ee13245f6f2a017e409fa9572bfbe254b20027ad/tests/pybambu/test_print_project_file.py)
and [mapping conventions](https://github.com/ClusterM/open-bamboo-networking/blob/c32b01039541909ecfa9707e8cb582f1b980a107/research/08.08-print-abi.md)
are based on public implementations and protocol notes, not vendor guarantees.
A supervised `0.7.4` attempt reached a matching running job but paused at layer
zero with `07FF-8012`. The operator canceled at the printer. This does not
establish which mapping field caused the fault. External feed and the first
layer still need supervised verification on this firmware.

### X1 Carbon live camera

**Off by default, independent of storage.** Starting with `0.3.0`, open **Panda Connect** over HTTPS, select
an eligible printer, open **Camera** and choose **Play camera**. From `0.4.0` you can also use the printer’s **Cameras**
and **Now** tabs after registering a camera. Use a browser with WebCodecs H.264 support. No SD card, extra
browser pairing, FFmpeg, published port or custom Connect server is needed.

To enable it, verify LAN live view on the X1C and the SHA-256 fingerprint of the camera's leaf certificate
on port 322. Set the driver option `live_camera: true` and set `camera_tls_fingerprint` in that printer's
endpoint options, then reconnect. Verify the camera fingerprint separately even if it matches MQTT. Never
put the LAN code in a URL or replace a pin just because the certificate changed. The camera uses the
existing `access_code_file` and the same literal private IPv4 address as pinned MQTT. Only the driver
instance `panda-connect` and X1 Carbon firmware `01.12.01.00` are supported. Set `live_camera: false`
and reconnect to disable it without affecting the storage setting.

**Native camera setup (optional, one binding per driver):**

1. Choose a unique camera name such as `x1c-chamber`. In the driver settings set `native_camera` to
   `x1c-chamber:<printer UUID>` using the X1C's full lowercase Connect printer ID, not its serial.
   Keep `live_camera: true`, the verified endpoint options and your existing storage setting.
2. Reload Connect, then open **Printers → X1 Carbon → Cameras → Add camera**. Choose the Panda
   **X1 Carbon** type and enter the same camera name. No stream URL, password or additional port is needed.
   Don't choose the generic camera. The first serving camera also appears on **Now**.
3. Wait for the standby illustration, then select **Live**. If you opened Now before the camera was
   ready, reload it. Connect beta.4 requires a still image before it offers the module's live view.
   Panda supplies a periodically refreshed JPEG illustration, not a photo. Connect can announce this
   as a camera frame. It does not require a connection to the printer's camera.

Disabling or changing the binding stops the illustration updates but does not remove the camera from
Connect. The last illustration may stay visible for five minutes. Remove the old entry under **Cameras**
when retiring the integration. Confirm the exact name first; removal also deletes that camera's grants.

**Who can watch:** users need `view_resource` on the driver and `observe` on the printer. For the
bound printer they also need `observe` on its camera, including from the original Panda page. Connect
can copy printer grants when creating the camera. Review access before enabling it. The module checks
permissions on each request as the signed-in caller. It requires exactly one matching connected session.
Metadata checks don't start video. Keep the name and binding together: deleting the camera may disable
playback, and clearing the binding restores printer-only checks. To disable video, turn off `live_camera`.

The manifest declares `operate` because Connect requires it for a module that offers a camera type.
On beta.4 the module can supply its own camera's illustration without a printer grant. Do not grant the
module operator rights on a printer. Viewers don't need `operate` to watch video.

The first viewer opens a pinned RTSPS connection. Viewers share that connection through short, non-cacheable
requests to Connect. The module buffers at most 120 recent H.264 access units (4 MiB total) in memory and
does not record them. **Stop camera**, changing printers, leaving the page or hiding the tab clears the
picture and stops polling. The stream closes about three seconds after the last viewer stops polling.
An interrupted stream needs another explicit start. After a pin or authentication error, verify the
certificate and access code before reconnecting the monitor. This client supports a single H.264 track
with RTP over TCP and marked access units up to 512 KiB. No audio, recording or printer snapshots are provided.

**Verification.** On isolated stock beta.4, the packaged driver played synthetic 1080p video in Safari and
Chrome. Two Chrome viewers shared one simulated camera connection. Disabling the camera prevented dials;
a mismatched pin prevented authentication and playback. Separate signed-in tests verified that revoking
printer or driver access stopped delivery on the next request. On a real LAN-only X1C, a pinned RTSPS
`DESCRIBE` authenticated with Digest and reported one H.264 track. A separate eight-second stream check
while printing assembled 240 H.264 access units, including eight keyframes. The largest unit was 32,081 bytes.
This check counted units in memory without displaying or recording video; it did not test browser playback.

With the packaged `0.4.0` driver, Chrome played synthetic 1080p video in **Cameras** and **Now**. Revoking
camera access blocked both the native and extension routes while printer access remained available.
An unfocused Safari window showed moving synthetic video but stopped when polling gaps exceeded the
idle timeout. Keep the window in front and restart Live if needed. On the installed stock host, signed-in
Safari showed the standby illustration and Live button on both tabs without starting a real stream.

### Module contract

- **Module identity:** short name `panda-connect`, version `0.8.3`, license
  `AGPL-3.0-only`, Go module path `github.com/skaronator/panda-connect`
  (derived namespace `com.github.aux.skaronator.panda-connect`, qualified
  driver type `com.github.aux.skaronator.panda-connect/panda-connect`).
- **Narrowed contract:** both `cmd/panda-connect-module/module.yaml`
  (`driver.dialect` / `driver.baseline`) and `internal/bambu.X1CMonitor` allow
  only model `X1 Carbon` (exact `ota.product_name` `Bambu Lab X1-Carbon`) and
  declare `core.command.send_state_info`, `core.command.send_info`,
  `core.command.send_file_info`, non-sequential `core.feature.file_upload`,
  and the job-bound `core.command.pause_print`, `core.command.resume_print` and
  `core.command.stop_print` as the ceiling. The driver checks storage and controls
  independently. Only upload-eligible sessions implement `Transfers`. Only `PRINTING`
  and `PAUSED` declare job controls.
  H3C, A1 mini, P2S, unhyphenated `Bambu Lab X1 Carbon`, and unknown models are
  refused after `get_version` before `pushall`. No print-dispatch command is
  exposed; `Filesystem` is exposed only by an eligible session.
- **Module settings (`options`):** optional `timeout` (`duration`, default
  `15s`), `stale_after` (`duration`, default `2m0s`), `read_only_storage`,
  `allow_uploads`, `allow_print_controls`, `allow_print_dispatch` and `live_camera` (all `bool`, default `false`), and
  `native_camera` (string, empty by default). Unknown fields and
  non-positive durations are rejected. Diagnostics log only to stderr; stdout
  carries only the wire handshake and RPC stream.
- **Allowed endpoint options:** `serial`, `access_code_file`, `tls_fingerprint`
  or `ca_file` (not both; no unverified TLS), optional `tls_server_name` and `camera_tls_fingerprint`.
  Any other endpoint option (including `allow_uploads`, `print_manifest_file`,
  and `ftps_port`) is rejected with `INVALID_CONFIG` before dialing.
- **Manifest semantics note:** `module.yaml` requires `core: ">=0.1.0-beta.4"`
  and `core-driver.state`, `core-driver.capabilities`, `core-driver.ended`, `core-device.get`,
  `core-device.jobs`, `core-device.job_history`, `core-access.check`, `core-camera.accept`, `core-driver.content` and
  `core-driver.progress`. The installer also asks for a persistent module data
  directory (`needs.data`) for the dispatch journal, not a database or listener.
  The non-sequential `core.feature.file_upload` baseline
  is also declared; beta.4 may report that baseline even when a session is not
  upload-eligible. Under `v0.1.0-beta.4`, manifest `egress` entries accept only a static
  `host` or a module-level `string`/`url` option, not per-endpoint
  `endpoint.Address`, so `egress` is omitted even though the module dials each
  configured endpoint address over TLS/MQTT (default port `8883`) and, only on demand for eligible
  sessions, implicit FTPS on port `990` or RTSPS on port `322`.
- **Nested server alignment:** updating the root module to Go `1.27.5` and SDK
  `v0.1.0-beta.4` required aligning `server/go.mod` to Go `1.27.5`,
  `prusa-connect v0.1.0-beta.4`, and SDK `v0.1.0-beta.4` because its local
  `replace` pulls the root SDK via MVS and beta.1 `resourcehost` did not
  implement `deviceapi.Fleet.Send` or `storageapi.Files.Move`. `.github/workflows/ci.yml`
  was bumped to Go `1.27.5`; `Dockerfile` keeps its pinned base-image digest.
- **X1C telemetry projection:** only the `Bambu Lab X1-Carbon` profile maps
  `print.ams` units `0..1` (trays `0..3`) onto head `0` feeder slots `0.0..0.7`
  by stable index `4*unit+local`, omitting `feeder/model`, `feeder/type`, and
  MMU codes. Active external spool selection (`tray_now: "254"`) is reported
  under `/bambu/external_spool/...` (and on head `0` only when confirmed no
  feeder is attached, `slot_count: 0`); unloaded `vt_tray` config and external
  usage are never published. `/temperature/chamber` comes only from unpacked
  `print.device.ctc.info.temp` in `0..120` °C with no target. Offline retest
  captures confirm global `tray_now` values `1` (A2->`0.1`), `5` (B2->`0.5`),
  `6` (B3->`0.6`), and `255` (none); `0, 2, 3, 4, 7` and `254` with attached AMS
  remain unverified on hardware. Malformed optional AMS, `vt_tray`, or chamber
  fields fail closed to unknown/cleared state without ending the monitor session.
- **Reproducible Linux ARM64 packaging:** use Go 1.27.5, Node.js 24 or newer, npm and Python 3.
  The UI uses the Svelte compiler pinned in `ui/package-lock.json` and the stock host's Svelte runtime.

```sh
npm --prefix ui ci --ignore-scripts
npm --prefix ui test
./scripts/package-module.sh
```

To check the layout with a simulated printer, run `node scripts/test-layout.mjs` after building the UI.
Set `CHROME` to the Chrome or Chromium executable if needed. No Connect server or printer is required.

Set `OUT_DIR` to write elsewhere (default: Git-ignored
`bin/panda-connect-module/`). The script stages in a fresh temporary directory,
never removes user directories, refuses to overwrite unrelated files inside an
existing release directory, and writes:

- `$OUT_DIR/panda-connect/module.yaml`
- `$OUT_DIR/panda-connect/panda-connect_linux_arm64` (static, stripped, `-trimpath -buildvcs=false -ldflags="-s -w -buildid="`)
- `$OUT_DIR/panda-connect/ui/` (browser entry, page, job controls, print review, native camera view, reader, upload client, player and English/German translations)
- `$OUT_DIR/panda-connect/checksums.txt`
- `$OUT_DIR/panda-connect-0.8.3.tar.gz` (sorted USTAR entries, no `./` prefix, `mtime=0`, `uid=gid=0`, gzip `mtime=0`)

## Driver endpoint options

| Option | Meaning |
| --- | --- |
| `serial` | Required printer serial; checked against the identity reply |
| `access_code_file` | Required path to the secret file, read on each connection |
| `tls_fingerprint` | SHA-256 of the exact DER printer certificate, hexadecimal |
| `ca_file` | Alternative to pinning: a PEM CA bundle with normal TLS verification |
| `tls_server_name` | Optional name to verify when using a CA bundle |
| `ftps_port` | Implicit FTPS port, default `990` on the MQTT endpoint host |
| `allow_uploads` | In the in-process H3C driver, `true` opts in to experimental uploads; default `false`. The X1C module uses this as a module option, not an endpoint option. |
| `print_manifest_file` | Absolute path in the server to a trusted approval manifest; unset disables dispatch |

Endpoint addresses accept a host or `host:port` (default `8883`), never
credentials or URL schemes. TLS is restricted to 1.2 for printer compatibility;
there is no unverified connection option. A certificate change requires
verification and a new endpoint pin.

`timeout` defaults to `15s` for the initial handshake and status refresh.
`stale_after` defaults to `2m` of telemetry silence. Prusa Connect handles
reconnection when the driver closes a lost or stale stream.

## H3C controls

Send `POST /api/v1/devices/{id}/commands` with a `core.command.` verb and string
values in `args`. Fetch the device capabilities first for argument descriptors.

| Verb suffix | Argument or state required |
| --- | --- |
| `send_state_info` | No arguments; requests a full status report |
| `pause_print` | `PRINTING` |
| `resume_print` | `PAUSED` |
| `stop_print` | `PRINTING`, `PAUSED`, or `BUSY` |
| `set_nozzle_temperature` | `nozzle_temperature`: integer from 0 to 350 °C for the active nozzle |
| `set_bed_temperature` | `bed_temperature`: integer from 0 to 120 °C |

These are [H3C machine limits](https://wiki.bambulab.com/en/h3c/manual/faq), not
recommended temperatures for your filament or build plate. If a command times
out or the printer disconnects before confirming it, check the panel before
retrying. Only test physical controls, uploads, or print starts with the
operator's approval and the printer in a safe state. Panda Connect has no axis
motion, chamber controls, or filament and drying controls.

## H3C storage and print dispatch

Use `GET /api/v1/devices/{id}/storages?refresh=true` to check the FTPS mount.
Browse with `GET /api/v1/devices/{id}/files?path=sdcard&refresh=true`. If the
response says `reading: true`, retry without `refresh`. Refresh again to see
changes made by other clients. There is no download, delete, or create-folder API.

Uploads and print dispatch are off by default and unverified on hardware.
Uploads require `allow_uploads: "true"` and are limited to 2 GiB. Use a fresh
filename and keep other clients from writing to the destination directory: the
existence check and upload are separate operations. A failed transfer can leave
a partial file; inspect it before trying again.

For supervised print testing, set `print_manifest_file` to a trusted read-only
file mounted inside the server. Each entry must approve an already-sliced,
root-level `.gcode.3mf` with a simple ASCII basename. Replace the sample size
and SHA-256 with the values from the actual file:

```json
{
  "prints": [{
    "path": "sdcard/fixture.gcode.3mf",
    "sha256": "0000000000000000000000000000000000000000000000000000000000000000",
    "size": 12345,
    "model": "H3C",
    "plate": 1,
    "single_plate": true,
    "filaments": [{"tool": "0.0", "material": "PLA", "nozzle_diameter": 0.4}]
  }]
}
```

The approval means the archive contains only plate 1, its intended slice is
`Metadata/plate_1.gcode`, and the file, build plate, and calibration are suitable.
Panda Connect checks the size and digest but does not inspect the slice. Don't
generate approvals from untrusted project metadata. List every used filament in
slicer order, starting at index zero with no gaps. Each source must be an AMS 3H
slot explicitly linked to an installed `HS01` or `HH01` 1.75 mm PrintTool. The
reported material and nozzle diameter must match. External spools and duplicate
sources are unsupported.

The host `/print` route takes a path. To override tool assignments, use
`core.command.start_print` with `tool_mapping` as a JSON array encoded in a
string, such as `["0.0"]`. The command requests material routing; firmware still
chooses the rack nozzle. Keep the file, routing, and printer state unchanged
through dispatch because verification and print start are separate operations.

## H3C camera

With LAN liveview available on the printer, get the host printer ID from
`GET /api/v1/devices`. Create the camera with `PUT /api/v1/cameras/h3c-live`,
`Content-Type: application/json`, and `If-None-Match: *`. Use an authorized
session or bearer token on hosts with login enabled.

```json
{
  "type": "panda-connect-rtsps",
  "config": {
    "printer": "<host printer ID>",
    "address": "192.168.1.100",
    "access_code_file": "/run/secrets/bambu_access_code",
    "tls_fingerprint": "<verified SHA-256 camera certificate fingerprint>"
  }
}
```

Enter the private IP with no scheme or port. The adapter uses RTSPS on port
322. Verify the camera certificate separately, even if it matches the MQTT
pin. You can use `ca_file` and optionally `tls_server_name` instead of a pin.
Keep the access code out of URLs and camera config. The adapter's internal
loopback relay is plaintext; isolate the container from untrusted processes.

The Compose image includes FFmpeg for HTTP live view. Select `h3c-live` on the
dashboard and press **Play**. The tile is blank before playback because the
adapter does not provide thumbnails. For H.264 over WebRTC, post a receive-only
SDP offer as `application/sdp` to `/api/v1/cameras/h3c-live/webrtc`. The client
must be able to reach the host's ICE candidates, including UDP ports. There is
no snapshot, audio, or H.265 conversion support. Existing `pandalink-rtsps`
and `pandalink-h3c` camera records still work.

## Development

Run `task check` for both Go modules or `task` to list available tasks. The Go
tests use TLS MQTT, FTPS, and RTSP fakes and never contact a printer.

[`testdata/`](testdata/) contains sanitized H3C captures, reduced public
[A1 mini reports](https://github.com/sksat/bambu-rs/tree/ad3da2b6e86bae853eafc51d4fb487dc0efebf87/tests/fixtures),
a reduced public [P2S version reply](https://github.com/ClusterM/open-bamboo-networking/blob/fcba35db1036a3dd09dcae40c84a7bb792c48c8a/research/12.01-status.md),
and reduced synthetic X1 Carbon fixtures (`x1c-version.synthetic.json`,
`x1c-finish.synthetic.json`, `x1c-running.synthetic.json`,
`x1c-ams-a2-running.synthetic.json`, `x1c-ams-b2-pause-hms.synthetic.json`,
`x1c-ams-b2-resumed.synthetic.json`, `x1c-ams-finish.synthetic.json`).
Files ending in `.synthetic.json` are test inputs, not hardware captures.

Dependencies are pinned in [`go.mod`](go.mod) and [`server/go.mod`](server/go.mod).
If the Renovate GitHub app is installed, it groups server and SDK updates into a
single pull request.

Release Please uses [Conventional Commits](https://www.conventionalcommits.org/).
Merging a release PR publishes `ghcr.io/skaronator/panda-connect` for AMD64 and
ARM64 with the release tag and `latest`. PR builds do not publish images.

## License

Panda Connect's source is AGPL-3.0; see [LICENSE](LICENSE). Prusa Connect and its SDK
carry their upstream license terms. The Docker image combines both projects;
confirm the applicable distribution terms with the upstream maintainers before
publishing or redistributing it. This repository's license does not relicense
Prusa Connect.
