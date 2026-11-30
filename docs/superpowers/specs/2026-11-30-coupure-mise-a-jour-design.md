# Coupure de courant en pleine mise à jour : retour au démarrage

Courte conception, approuvée par Gary le 2026-11-30 (« Oui, ce plan »). Dépôt : CasaOS-Install (`install.sh`, `casaos-uninstall`).

## Pourquoi

Depuis v0.5.227, une mise à jour qui échoue remet la version d'avant (copie dans `/var/lib/casaos/update/undo`, remise par `onExit`). Une coupure de courant, ou un arrêt brutal, tue le script avant `onExit` : au redémarrage, la box tourne sur un mélange d'anciens et de nouveaux programmes, sur des bases peut-être migrées, et rien ne lit la copie (piste 3 de l'idée relevée chez Opsifier). Gary veut que la box revienne d'elle-même à la version d'avant (propriétaire).

## Buts, non-buts

- But : après une coupure entre la fin de la copie et la fin de la mise à jour, le démarrage suivant remet la copie **avant** que les services CasaOS démarrent.
- Non-but : reprendre ou relancer la mise à jour. Elle reste proposée, comme après un échec ordinaire (propriétaire, par le plan).
- Non-but : une coupure pendant la copie elle-même. Rien n'est encore changé, il n'y a rien à faire.
- Anti-but : remettre une copie après un échec ordinaire déjà traité, ou à chaque démarrage. Anti-but : bloquer le démarrage des services.

## Façons envisagées

1. **Marque « en cours » + service de démarrage posé par la mise à jour, script rangé dans la copie** (retenue, propriétaire). Ne dépend d'aucun fichier de la nouvelle version.
2. Service et script livrés par la release, dans le sysroot : la copie interrompue peut les avoir à moitié remplacés. Écartée.
3. Le cœur lit la copie à son démarrage : il démarre en dernier et c'est un des programmes peut-être à moitié remplacés. Écartée.

## Conception

- **Marque** `undo/running` : posée par `Save_For_Undo` juste après `complete`. Retirée dans `onExit` après la remise (réussie ou non), et avant `INSTALL_COMPLETED=1` sur le chemin qui réussit. Seule une coupure ou un arrêt brutal la laisse.
- **Script** `undo/undo-at-boot.sh` écrit par `Save_For_Undo` : les variables dont `Undo_Update` a besoin (`declare -p`) et la fonction elle-même (`declare -f`), puis l'appel. Le numéro revient avec les fichiers (fork-release est dans `files/`).
- **Service** `/etc/systemd/system/casaos-update-undo.service`, `Type=oneshot`, `ConditionPathExists=` sur la marque, `Before=` chacun de `CASA_SERVICES`, `WantedBy=multi-user.target`, activé à chaque copie. Sans marque il ne fait rien ; il reste installé (mon choix : pas d'activation/désactivation à chaque mise à jour) et `casaos-uninstall` le retire.
- **Au démarrage, ne rien arrêter** (mon choix, nécessaire) : `Undo_Update` arrête les services avant de remettre ; au démarrage leurs démarrages sont en attente derrière ce service, et un `systemctl stop` annulerait ces démarrages. Une variable `UNDO_AT_BOOT=1` saute l'arrêt.
- **Après la remise au démarrage**, la marque est retirée même si une partie a échoué, pour ne pas recommencer à chaque démarrage ; la copie reste alors (elle passe en `undo.kept` à la mise à jour suivante). Une ligne est ajoutée au journal de mise à jour.
- Une coupure entre le contrôle réussi des services et le retrait de la marque remet l'ancienne version sur une mise à jour qui avait réussi : sens sûr, accepté (mon choix).

## Preuves prévues

- `scripts/test-install-undo.sh` : script de démarrage généré et lancé (tout revient, aucun `systemctl stop`, marque retirée) ; marque absente après un échec ordinaire et après une réussite ; mutations.
- `update-undo-proof` (systemd, amd64 + arm64) : la mise à jour est tuée net (`kill -9`) après la copie, puis on joue le démarrage (services arrêtés, `systemctl start casaos-update-undo.service`, services démarrés) et on vérifie que l'ancienne version tourne et que son compte se connecte. Un vrai redémarrage n'est pas prouvé ainsi : l'ordre `Before=` est seulement lu avec `systemctl show`.

## Laissé au constructeur

Le nom exact des fonctions, la forme du message dans le journal.
