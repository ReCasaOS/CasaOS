# Coupure en pleine mise à jour — plan d'implémentation

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** une box coupée en pleine mise à jour remet la version d'avant au démarrage suivant, avant les services CasaOS.

**Architecture:** `Save_For_Undo` pose une marque `undo/running`, écrit `undo/undo-at-boot.sh` (variables + `Undo_Update` via `declare -p`/`declare -f`) et active `casaos-update-undo.service` (oneshot, `ConditionPathExists=` la marque, `Before=` les services). `onExit` et le chemin qui réussit retirent la marque.

**Tech Stack:** bash, systemd. Dépôt CasaOS-Install, worktree `D:\clients\casaos\_undo3`, nouvelle branche `feat/undo-at-boot` partie de `fix/undo-owner-calls` (PR #421).

**Spec:** `CasaOS/docs/superpowers/specs/2026-11-30-coupure-mise-a-jour-design.md`

## Global Constraints

- Marque : `${CASA_UNDO_DIR}/running` ; script : `${CASA_UNDO_DIR}/undo-at-boot.sh` ; unité : `/etc/systemd/system/casaos-update-undo.service` (sous `${CASA_UNDO_ROOT}` dans les tests).
- Au démarrage, `Undo_Update` n'arrête aucun service (`UNDO_AT_BOOT=1`).
- Fichiers en CRLF dans le checkout : modifier avec l'outil Edit, jamais par heredoc Python.
- Tests sous WSL `gpu-unlock-fw` sur copie LF (scratchpad `run-tests.sh`).
- Pas de trailer Co-Authored-By, pas de ligne « Generated with Claude Code » ; PR et commits en anglais.

## Review Focus

- Un échec ordinaire (onExit) laisse-t-il la marque ? Il ne doit pas : sinon le démarrage suivant remet une copie déjà traitée.
- Une remise au démarrage qui échoue en partie doit retirer la marque (pas de boucle à chaque démarrage) et garder la copie.
- Une première installation (rien à copier) ne pose ni marque ni service actif qui échoue.
- Le script de démarrage ne doit lire aucun fichier de la nouvelle version (seulement la copie).
- `casaos-uninstall` retire l'unité et son lien.

---

### Task 1: marque, script et service posés par la copie ; marque retirée par onExit et la réussite

**Files:**
- Modify: `install.sh` (`Save_For_Undo`, `Undo_Update`, `onExit`, ligne après `Check_Service_status`)
- Test: `scripts/test-install-undo.sh`

**Interfaces:**
- Produces: `Write_Undo_At_Boot()` (sans argument, retourne non-zéro en échec), variable `UNDO_AT_BOOT` (0 par défaut).

- [ ] Tests (échouent d'abord) dans `scripts/test-install-undo.sh` :
  - cas « failed » : après l'échec, `undo/running` absent.
  - nouveau cas « power cut » : `Save_For_Undo`, `replace`, puis `exit` sans trap (ou `kill -9 $$`) ; `running`, `undo-at-boot.sh` et l'unité existent ; l'unité contient `ConditionPathExists=…/running` et un `Before=` pour chacun des `CASA_SERVICES`. Puis `bash undo-at-boot.sh` : programmes, réglages, bases et `fork-release` d'avant ; aucune ligne `systemctl stop` dans `calls` ; `running` absent.
  - nouveau cas « boot undo fails » : tar d'extraction en échec ; `running` absent, copie présente.
  - cas « fresh » : ni marque ni unité.
  - la réussite : `sed` entre `Check_Service_status` et `INSTALL_COMPLETED=1` retire `running`.
- [ ] Implémenter : `Write_Undo_At_Boot` appelée à la fin de `Write_Undo_Copy` avant `complete`… puis `touch running` après `complete` ; `systemctl enable` (sortie ignorée hors systemd) ; `Undo_Update` saute la boucle d'arrêt si `UNDO_AT_BOOT` ; `onExit` retire `running` après `Undo_Update` ; la réussite retire `running` avant `INSTALL_COMPLETED=1`. Le script de démarrage retire `running` quoi qu'il arrive et ajoute une ligne à `CASAOS_UPDATE_LOG`.
- [ ] Toute la suite `scripts/test-*.sh` verte sous WSL ; mutations (marque jamais retirée par onExit, arrêt au démarrage, `Before=` manquant) chacune attrapée.
- [ ] Commit.

### Task 2: désinstallation

**Files:** Modify `casaos-uninstall` ; Test : `scripts/test-uninstall-data.sh` si elle couvre les unités, sinon un `grep` dans `test-install-undo.sh`.

- [ ] L'unité `casaos-update-undo.service` est désactivée et supprimée par `casaos-uninstall`. Test vert, commit.

### Task 3: preuve systemd et changelog

**Files:** Modify `scripts/update-undo-proof.sh`, `CHANGELOG.md` (Unreleased).

- [ ] Nouveau cas : lancer la mise à jour candidate en arrière-plan, la tuer net (`kill -9` sur son groupe) dès que `undo/running` existe et qu'une migration tourne (drop-in ou boucle d'attente sur la marque), arrêter les services, `systemctl start casaos-update-undo.service`, démarrer les services ; l'ancienne version tourne, son compte se connecte, `running` absent. Vérifier `systemctl show -p Before casaos-update-undo.service`.
- [ ] Ligne Unreleased ; push, PR (base `main` une fois #421 fusionnée, sinon `fix/undo-owner-calls`), run `update-undo-proof` vert amd64 + arm64.
- [ ] Relecture indépendante du diff complet, corrections, commit.
