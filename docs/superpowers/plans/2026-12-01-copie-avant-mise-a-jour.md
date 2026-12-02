# Copie des données avant mise à jour — plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** before an app update, copy the app's own data locally; put it back with the old image when the update fails, and on the owner's "Revenir à la version d'avant".

**Architecture:** a new `service/before_update*.go` group in CasaOS-AppManagement (selection, room check, take/restore, state) wired into `pullAndApply` for updates only, into the night (`app_auto_update.go`) and Update all (`compose_update_all.go`); new owner routes; CasaOS-UI adds the menu entries and the confirmations.

**Tech Stack:** Go 1.26 (AppManagement, oapi-codegen v1.12.4 from `api/app_management/openapi.yaml`), Vue 3 + Buefy + vitest (CasaOS-UI).

**Spec:** `CasaOS/docs/superpowers/specs/2026-12-01-copie-avant-mise-a-jour-design.md`

## Global Constraints

- Covered = entries of `BackupInventoryHere()` with empty `Skip` that are a named volume, or a bind whose `Path` is `/DATA/AppData/<app>` or under it. Everything else is "not covered": never copied, never written by a restore.
- Copy root: `/DATA/.recasaos/before-update/<app>/` (a package `var BeforeUpdateRoot` so tests point it at a temp dir).
- Copy tool: `cp --reflink=auto -a <src>/. <dst>/` (falls back to a full copy by itself).
- Room rule: after the copy, ≥ 10 % free on every filesystem the copy writes to; size counted full; the app's existing copy counts as freed.
- One copy per app; `manifest.json` with `"complete": true` written last; a copy without it is ignored and removed.
- Old images tagged `recasaos-before-update/<app>-<service>:<stamp>` while the copy exists.
- Data comes back automatically exactly when the old compose/image come back today (`keepNewDefinition(err)` false), never on `errUpNotConfirmed`.
- No copy for: git apps (`loadGitApp` finds one), settings saves (`pullAndApply` with a new `.env`), apps in `UpdateWithoutCopy`.
- Copy write fails → app restarted as it was, update ends with the error.
- Owner only for every new route and menu entry.
- Night: no room → new run state `no_copy_room`, not a failure, one alert the first night; app rolled back by the owner → skipped while the update it would apply has the main image it was rolled back from.
- No `Co-Authored-By` trailer, no "Generated with Claude Code" line (CI refuses them). UI copy in en, fr and pt_BR (the languages `Do not check for updates` exists in).
- AM tests run on Linux only (`service` package): `golang:1.26.8` in Docker on a copy of the worktree after `go generate ./main.go`. UI tests: Node 22 + `corepack pnpm@9`; `pnpm lint` must have no errors.

## Review Focus

1. Service killed or power cut during the copy: the previous copy must still be the one used, the half-written one ignored and removed at start. (Task 3 test `TestAnInterruptedCopyLeavesThePreviousOne`.)
2. Disk fills during the copy despite the estimate: the app runs again as it was, the old copy is intact, the update reports the error. (Task 4 test `TestACopyThatFailsRestartsTheAppAsItWas`.)
3. Restore asked while the app is busy (night, backup, another update): refused with the busy error, nothing touched. (Task 6 test `TestARestoreOfABusyAppIsRefused`.)
4. App with no covered entry (all binds outside AppData): the copy holds compose and `.env` only, the button still works and names what is not covered. (Task 1 test `TestAnAppWithNothingOfItsOwnIsAllNotCovered`, Task 7 spec.)
5. `/DATA` on mergerfs, no reflink: the plain copy path gives the same result. (Task 3 tests use a plain temp dir, which is that path.)

---

### Task 1: What is copied

**Files:**
- Create: `service/before_update.go`
- Test: `service/before_update_internal_test.go`

**Interfaces:**
- Produces: `var BeforeUpdateRoot = "/DATA/.recasaos/before-update"`; `var appDataRoot = "/DATA/AppData"`; `func beforeUpdateEntries(app string, inventory []BackupEntry) (covered, notCovered []BackupEntry)`; `type BeforeUpdateManifest struct { App string; TakenAt time.Time; From, To string /* main image before, after */; Images map[string]string /* service → image ID before */; Entries []BeforeUpdateEntry; NotCovered []string /* paths */; Bytes int64; Complete bool }` with json tags snake_case; `type BeforeUpdateEntry struct { Path string; Copy string /* "data/<n>" */ }`; `func beforeUpdateDir(app string) string`.

- [ ] **Step 1: tests**
  - `TestOnlyTheAppsOwnFoldersAreCovered`: inventory for app `immich` = bind `/DATA/AppData/immich/pgdata`, bind `/DATA/AppData/immich` , volume `immich_model-cache` (Kind volume, Path `/var/lib/docker/volumes/immich_model-cache/_data`), bind `/DATA/Media/Photos`, bind `/DATA/AppData/immich-other/x`, bind `/DATA/AppData/immich/cache` with `Skip` set → covered = the two AppData/immich binds and the volume; notCovered = `/DATA/Media/Photos` and `/DATA/AppData/immich-other/x`; the skipped entry in neither.
  - `TestAnAppWithNothingOfItsOwnIsAllNotCovered`: only `/DATA/Downloads` → covered empty, notCovered `[/DATA/Downloads]`.
- [ ] **Step 2:** run, expect FAIL (undefined).
- [ ] **Step 3:** implement; a prefix match must not take `/DATA/AppData/immich-other` for `immich` (compare `path == root` or `HasPrefix(path, root+"/")`).
- [ ] **Step 4:** run, expect PASS.
- [ ] **Step 5:** commit `feat(update): what a copy before an update covers`.

### Task 2: Room on the disk

**Files:**
- Create: `service/before_update_room.go`
- Test: `service/before_update_room_internal_test.go`

**Interfaces:**
- Consumes: Task 1 entries.
- Produces: `type beforeUpdateRoom struct { Fits bool; Need int64; Short []string /* mount points too full */ }`; `func checkBeforeUpdateRoom(entries []BackupEntry, oldCopy int64, sizeOf func(path string) (int64, error), disk func(path string) (fs string, free, total int64, err error)) (beforeUpdateRoom, error)`; production defaults `var dirSize = …` (walk, `Lstat` sizes) and `var diskOf = …` (`unix.Statfs` + device id as fs key). The destination fs is `disk(BeforeUpdateRoot)`'s; every entry is written there, so the need is summed on that one fs.

- [ ] **Step 1: tests** (fakes for `sizeOf` and `disk`)
  - `TestACopyThatLeavesTenPercentFits`: total 1000, free 300, need 190 → Fits (110 left ≥ 100).
  - `TestACopyThatLeavesLessThanTenPercentDoesNot`: free 300, need 210 → !Fits, Short = [that fs].
  - `TestTheOldCopyCountsAsFreed`: free 150, need 190, oldCopy 150 → Fits.
  - `TestASizeThatCannotBeReadIsAnError`: sizeOf errors → error returned (the caller treats it as no room).
- [ ] **Step 2:** run, FAIL. **Step 3:** implement. **Step 4:** PASS. **Step 5:** commit `feat(update): room for a copy before an update`.

### Task 3: Take, read, put back, drop a copy

**Files:**
- Create: `service/before_update_copy.go`
- Test: `service/before_update_copy_internal_test.go`

**Interfaces:**
- Consumes: Tasks 1–2.
- Produces:
  - `var copyTree = func(ctx context.Context, src, dst string) error` (runs `cp --reflink=auto -a src/. dst/`; tests replace it).
  - `func takeBeforeUpdateCopy(ctx context.Context, app *ComposeApp, covered, notCovered []BackupEntry, from, to string, images map[string]string) (BeforeUpdateManifest, error)`: writes into `<root>/<app>.new/` (data/<n>, the compose files, `.env` if any, manifest with `complete` last), then swaps: old dir → `<app>.old`, `.new` → `<app>`, removes `.old`.
  - `func readBeforeUpdateCopy(app string) (*BeforeUpdateManifest, error)`: nil, nil when there is none or it is not complete.
  - `func putBeforeUpdateDataBack(ctx context.Context, m BeforeUpdateManifest) error`: for each entry, empty `Path` (contents, not the dir itself) and `copyTree(copy, Path)`; also writes back the compose files and `.env`.
  - `func dropBeforeUpdateCopy(ctx context.Context, cli imageTagger, app string) error`: removes the dir and the tags (Task 4 names them).
  - `func sweepBeforeUpdateCopies(installed []string)`: removes `*.new`, `*.old`, incomplete copies and copies of apps not in `installed`.

- [ ] **Step 1: tests** (temp `BeforeUpdateRoot`, real `cp` — they run on Linux)
  - `TestACopyComesBackAsItWas`: files + a subdir + a symlink in a covered bind; take; change and add files; put back → tree equal to the original (contents, modes, symlink target), the added file gone.
  - `TestAnInterruptedCopyLeavesThePreviousOne`: take copy A; make `copyTree` fail on the second take → error, `readBeforeUpdateCopy` still returns A; then `sweepBeforeUpdateCopies` removes `<app>.new`.
  - `TestACopyWithoutCompleteIsNone`: manifest written with `complete:false` → `readBeforeUpdateCopy` = nil.
  - `TestTheSweepDropsCopiesOfAppsThatAreGone`: copies of `a` and `b`, installed `[a]` → `b` removed.
  - `TestNotCoveredFoldersAreNeverWritten`: put back with a notCovered path present → its contents untouched.
- [ ] **Step 2:** FAIL. **Step 3:** implement. **Step 4:** PASS. **Step 5:** commit `feat(update): take and put back a copy before an update`.

### Task 4: The copy in an update

**Files:**
- Modify: `service/compose_app.go` (`applyUpdate`, `PullAndApply`, `pullAndApply`; the settings-save callers keep no copy)
- Modify: `service/compose_rollback_images.go` (tag/untag helpers)
- Create: `service/before_update_apply.go`
- Test: `service/before_update_apply_internal_test.go` (use the fakes of `compose_rollback_images_internal_test.go` / `fakedocker_compose_test.go`)

**Interfaces:**
- Consumes: Tasks 1–3.
- Produces:
  - `type beforeUpdatePolicy int` with `copyNone` (settings saves, git apps), `copyRequired`, `copyIfRoom` (owner said update without a copy when there is no room).
  - `var ErrNoRoomForCopy = errors.New("not enough room on the disk for the copy before the update")` wrapped with the short mounts.
  - `func (a *ComposeApp) beforeUpdatePolicy(withoutCopy bool) beforeUpdatePolicy` → `copyNone` when `UpdateWithoutCopy.Has(a.Name)` or a git app, `copyIfRoom` when `withoutCopy`, else `copyRequired`.
  - `applyUpdate(ctx, yaml, gate bool, policy beforeUpdatePolicy)`; `Update(ctx, skipScan, withoutCopy bool)`; `UpdateNow(ctx, withoutCopy bool)`; `pullAndApply(ctx, yaml, newEnv, gate, policy)`.
  - `func holdBeforeUpdateImages(ctx context.Context, cli imageTagger, app string, held map[string]string, stamp string) error` and `func releaseBeforeUpdateImages(ctx context.Context, cli imageTagger, app string) error` (by the tag prefix).
- Order inside `pullAndApply` when policy ≠ `copyNone`, after the pull and the gate, before `UpWithCheckRequire`: room check (no room: `copyRequired` → return `ErrNoRoomForCopy`, handled like a blocked update — nothing recreated, no re-up; `copyIfRoom` → go on without copy); stop the app's containers; take the copy (error → defer restores files and re-ups the old app, as today); hold the images; drop the previous copy's tags. In the defer, when `!success` and a copy was taken this run: stop, `putBeforeUpdateDataBack`, then the existing compose/env/tag restore and `a.up`.
- `RecordAppEvent(a.Name, "copied-before-update", before, after, "<size> in <duration>")`; on an automatic return `RecordAppEvent(…, "put-back-before-update", …)`.

- [ ] **Step 1: tests**
  - `TestAFailedUpdatePutsTheDataBack`: covered bind with `db=v1`; the new version's start writes `db=v2` then fails → after the update, the file reads `v1`, compose is the old one.
  - `TestAnUpdateNotConfirmedKeepsItsData`: start returns `errUpNotConfirmed` after writing `v2` → `v2` stays, new compose stays, the copy exists.
  - `TestNoRoomStopsAnUpdateThatNeedsACopy`: `diskOf` says full, `copyRequired` → `ErrNoRoomForCopy`, no container recreated, no copy.
  - `TestNoRoomGoesOnWhenTheOwnerSaidSo`: same with `copyIfRoom` → updated, no copy.
  - `TestACopyThatFailsRestartsTheAppAsItWas`: `copyTree` fails → error returned, old compose, app up again (fake saw `up` with the old definition), previous copy intact.
  - `TestASettingsSaveTakesNoCopy`: `pullAndApply` with a new `.env` → `copyTree` never called.
- [ ] **Step 2:** FAIL. **Step 3:** implement; update every caller of `Update`/`UpdateNow`/`applyUpdate` (`git grep -n "\.Update(\|UpdateNow(\|applyUpdate("`) with `false`/the right policy. **Step 4:** PASS, then `go test ./service/ ./route/...` (only the two Docker-less failures known on main may fail). **Step 5:** commit `feat(update): copy an app's data before its update, put it back if it fails`.

### Task 5: The night and Update all

**Files:**
- Modify: `api/app_management/openapi.yaml` (`ComposeAppUpdateRunApp.state` enum + `no_copy_room`; `ComposeAppUpdatePlanApp` + `copy_room: boolean`, `copy_bytes: integer`; `ComposeAppUpdateRequest` + `without_copy: [string]`)
- Modify: `service/app_auto_update.go`, `service/compose_update_all.go`, `route/v2/compose_updates.go`
- Test: `service/app_auto_update_internal_test.go`, `service/compose_update_all_internal_test.go` (add cases)

**Interfaces:**
- Consumes: Task 4 (`ErrNoRoomForCopy`, `UpdateNow(ctx, withoutCopy)`). `RolledBackFrom` is defined here; Task 6 writes it.
- Produces: `autoUpdateState.NoRoom map[string]bool` (`no_room`), `autoUpdateState.RolledBackFrom map[string]string` (`rolled_back_from`, app → main image left); `func beforeUpdateRoomFor(app *ComposeApp) (fits bool, bytes int64)` used by `PlanUpdateAll`; `StartUpdateAll(ids, withoutCopy []string, update …)` and `UpdateOneForRun(ctx, id, withoutCopy bool)`.

- [ ] **Step 1: tests**
  - `TestANightWithoutRoomLeavesTheAppAndSaysWhy`: no room → entry state `no_copy_room`, message "left as it is: not enough room for the copy before the update", `Failures[app]` unchanged.
  - `TestTheFirstNightWithoutRoomIsAlertedOnce`: two nights without room → the told list holds the app the first night only; a night with room clears `NoRoom[app]`.
  - `TestARolledBackAppWaitsForANewerVersion`: `RolledBackFrom[app]` = the main image of the available update → not updated (state `current`, message "left at the version the owner went back to"); a different main image → updated and the entry cleared.
  - `TestUpdateAllPlanSaysWhichAppsHaveNoRoom`: plan entries carry `copy_room`.
  - `TestAnUpdatedEntrySaysTheCopy`: a night or Update all entry `updated` with a copy has the message "copy before the update kept (<size>)"; without copy, "updated without a copy".
  - `TestUpdateAllUpdatesWithoutCopyOnlyTheAppsNamed`: `without_copy=[b]`, no room for a and b → a `no_copy_room`, b updated.
- [ ] **Step 2:** FAIL. **Step 3:** implement (regenerate codegen with `go generate ./main.go`); the alert goes through `tellAutoUpdateNight` like the newly blocked apps. **Step 4:** PASS. **Step 5:** commit `feat(update): the night and Update all with the copy before an update`.

### Task 6: Routes, the owner's return, cleanup

**Files:**
- Modify: `api/app_management/openapi.yaml`, `service/dashboard_hidden.go` (new list), `route/v2/compose_app.go` (uninstall, `UpdateComposeApp` query `without_copy`), app grid item (`update_without_copy`, `before_update` booleans, where `update_checks_off` is filled)
- Create: `route/v2/before_update.go`, `service/before_update_restore.go`
- Modify: service start-up (where other sweeps run) to call `sweepBeforeUpdateCopies`
- Test: `route/v2/before_update_internal_test.go`, `service/before_update_restore_internal_test.go`

**Interfaces:**
- Consumes: Tasks 1–5.
- Produces:
  - `var UpdateWithoutCopyPath = "/var/lib/casaos/update-without-copy.json"`, `var UpdateWithoutCopy = &appList{…}`.
  - `func RestoreBeforeUpdate(ctx context.Context, app string) error`: `Begin(app, "restore")` (busy → its error), read the copy (none → `ErrNoCopyBeforeUpdate`), stop, put data/compose/env back, point tags at the held images, up, set `RolledBackFrom[app]` = manifest `To`, `RecordAppEvent(app, "went-back-before-update", To, From, "")`.
  - Routes (owner only, `VisibilityApp` parameter like `/update-checks/{app}`): `GET /before-update/{app}` → `{copy?: {taken_at, from, to, bytes, not_covered: [string]}, room: {fits, bytes}}`; `POST /before-update/{app}/restore` → 202 / 404 none / 409 busy; `DELETE /before-update/{app}` → 200; `GET|PUT /update-without-copy/{app}` with `{on: boolean}`; `PUT /compose/{id}?without_copy=true`.
  - Uninstall: `dropBeforeUpdateCopy`, `UpdateWithoutCopy.Set(id, false)`, delete `RolledBackFrom[id]`.

- [ ] **Step 1: tests**
  - `TestTheOwnerGoesBackToTheVersionBefore`: after an update with a copy, restore → data, compose and image as before, `RolledBackFrom` set.
  - `TestARestoreOfABusyAppIsRefused`: `Begin(app,"backup")` held → `ErrAppBusy`-kind error (whatever `Begin` returns), nothing changed.
  - `TestOnlyTheOwnerSeesOrUsesTheCopy`: user account → 403 on the four routes (follow `TestOnlyTheOwnerTurnsAnAppsUpdateChecksOff`).
  - `TestAnUninstallDropsTheCopy`: copy + without-copy flag → both gone after uninstall.
  - `TestGoingBackTwiceUsesTheSameCopy`: restore, write, restore again → data back to the copy.
- [ ] **Step 2:** FAIL. **Step 3:** implement. **Step 4:** PASS + `go test ./service/ ./route/...`. **Step 5:** commit `feat(update): go back to the version before, from the app's menu`.

### Task 7: The interface

**Files (CasaOS-UI):**
- Modify: `src/service/updates.js` (`getBeforeUpdate(app)`, `restoreBeforeUpdate(app)`, `dropBeforeUpdate(app)`, `setUpdateWithoutCopy(app, on)`, update with `without_copy`)
- Modify: `src/components/Apps/AppCard.vue` (+ spec): in the menu, owner + v2 app + not git: "Revenir à la version d'avant" when `item.before_update`; "Supprimer la copie d'avant (taille)"; "Mettre à jour sans copie" / "Mettre à jour avec une copie" toggle. The Update / Check then update flow reads `getBeforeUpdate` first: `room.fits` false and the app not without-copy → confirm "Pas assez de place pour la copie d'avant (X nécessaires). Mettre à jour sans copie ?" → yes sends `without_copy`.
- Modify: `src/components/Apps/UpdateAllModal.vue`, `updateAll.js` (+ specs): apps with `copy_room:false` listed before starting, each with "sans copie" checked or not (default not: skipped); `STATE_LABELS.no_copy_room`; the night report label of the same state wherever `STATE_LABELS` is used.
- Modify: `src/assets/lang/en_US.json`, `fr_FR.json`, `pt_BR.json` (the files holding `Do not check for updates`).

Restore confirmation text (en; fr/pt_BR translated): "Go back to {from}, as it was on {date}? Everything {app} wrote since the update is lost. Not put back: {paths}." — the last sentence only when `not_covered` is not empty.

- [ ] **Step 1: tests** (`AppCard.spec.js`, `UpdateAllModal.spec.js`)
  - menu shows the three entries for the owner only; none for a git app;
  - restore confirm text holds the date, the version, "is lost" and the not-covered path; confirming calls `restoreBeforeUpdate`;
  - an update with no room asks, and sends `without_copy` only after yes;
  - Update all lists the app without room and sends it in `without_copy` only when ticked;
  - `no_copy_room` has a label.
- [ ] **Step 2:** FAIL. **Step 3:** implement. **Step 4:** whole suite with Node 22 + `pnpm lint`. **Step 5:** commit `feat(update): copy before an update in the app menu and Update all`.

### Task 8: End-to-end check in the installer

**Files (CasaOS-Install):** `.github/workflows/install-check.yml` (a step after the existing app update step, or after installing the test app)

- [ ] **Step 1:** add a step "The update kept a copy before it": after an app update in the check, `GET /v2/app_management/before-update/<app>` returns a copy with `taken_at`, and `ls /DATA/.recasaos/before-update/<app>/manifest.json` exists; then `POST …/restore` returns 202 and, after the app is up, `GET /v2/app_management/compose/<app>` reports the old main image.
- [ ] **Step 2:** run it with `gh workflow run install-check.yml --ref <branch> -f tag=<pre-release>` once AM and UI are tagged; expect green.
- [ ] **Step 3:** commit `test(install-check): the copy before an update and the way back`.
