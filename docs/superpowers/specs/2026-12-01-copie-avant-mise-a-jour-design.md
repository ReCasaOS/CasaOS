# Copie des données d'une app avant sa mise à jour

Date : 2026-12-01. Statut : livré dans l'installeur v0.5.250 (2026-12-02).

## Pourquoi

Une mise à jour d'app peut migrer sa base (schéma, format) au premier démarrage. Aujourd'hui, si la mise à jour échoue, AppManagement remet l'ancienne image et l'ancien fichier Compose (`pullAndApply`, v0.5.167), mais **pas les données** : une base déjà migrée par la nouvelle version peut être illisible pour l'ancienne. Et quand la nouvelle version démarre puis se révèle cassée plus tard, il n'y a aucun moyen de revenir. (propriétaire : « une base cassée par une migration de la nouvelle version »)

Idée relevée chez Home Assistant OS le 2026-11-05, demandée par Gary le 2026-11-06, jamais faite.

## Ce qu'on veut

- Avant de remplacer une app par sa nouvelle version, une copie **locale** de ses données, prise app arrêtée.
- **Retour automatique** : si la mise à jour échoue (l'app ne redémarre pas), l'ancienne image, l'ancien Compose **et** les données d'avant sont remis. (propriétaire, B)
- **Bouton « Revenir à la version d'avant »** sur l'app, tant que la copie existe, quand la nouvelle version démarre mais se révèle cassée. Ce qui a été écrit depuis la mise à jour est perdu, et c'est dit avant de confirmer. (propriétaire, B)

### Hors du but

- Remplacer les sauvegardes vers une destination : la copie est locale, elle ne protège pas d'un disque qui lâche.
- Garder plusieurs versions : une seule copie par app.
- Les apps Git (`UpdateGitApp`, reconstruction sur commit) : pas dans ce lot (mon choix — elles se mettent à jour à chaque commit, une copie à chaque fois coûterait cher ; à revoir si demandé).
- Les modifications de réglages (`pullAndApply` avec un nouveau `.env`) : ce n'est pas une mise à jour, pas de copie.

### À ne pas faire (anti-buts)

- Remplir le disque de données.
- Laisser l'app arrêtée longtemps sans le dire, ou la laisser arrêtée si la copie échoue.
- Une restauration qui écrase des données sans confirmation (bouton).

## Approches

1. **Copie simple des dossiers de l'app**, par référence quand le système de fichiers le permet (`cp --reflink=auto -a` : btrfs, xfs → quasi instantané), copie normale sinon. Marche partout, réutilise l'inventaire des sauvegardes. **Choisie** (propriétaire : « Oui, la 1 »).
2. Instantanés du système de fichiers (btrfs, ZFS, LVM) : instantané mais minorité de box, la 1 resterait nécessaire en secours.
3. Dépôt restic local : dédoublonné, mais première passe lente et plus de pièces.

## Comment

### Ce qui est copié

Seulement ce qui appartient à l'app (propriétaire, 2026-12-01) : dans son inventaire de sauvegarde moins les exclusions de la box (`BackupInventoryHere`), les dossiers montés situés sous `/DATA/AppData/<app>` et ses volumes nommés (chemin résolu par Docker). C'est là que vivent les bases. Plus le fichier Compose et le `.env` d'avant. Les entrées marquées `Skip` ne sont pas copiées.

Les autres dossiers montés (`/DATA/Media`, `/DATA/Downloads`, un dossier partagé avec d'autres apps, des To de photos) ne sont **ni copiés ni remis** : les remettre écraserait les fichiers d'autres apps et ce que le propriétaire a ajouté. Le manifeste les liste comme « non couverts », et la confirmation du bouton les nomme.

### Où

`/DATA/.recasaos/before-update/<app>/` (mon choix ; sur le même système de fichiers que `/DATA/AppData`, pour que la copie par référence marche pour les dossiers ; les volumes nommés, sous la racine de Docker, sont sur un autre système de fichiers et sont copiés en entier — accepté, mon choix) avec :
- `data/<n>/` une copie par entrée de l'inventaire ;
- `manifest.json` : date, version d'avant et d'après, image(s) d'avant par service (digest), liste des entrées (chemin d'origine → dossier de copie), taille, `complete: true` écrit en dernier.

Une copie sans `complete: true` ne compte pas et est supprimée au prochain passage.

### L'image d'avant

Le nettoyage hebdomadaire des images peut supprimer l'ancienne image une fois l'app mise à jour : le bouton n'aurait plus rien à remettre. L'image d'avant de chaque service reçoit un tag à nous (`recasaos-before-update/<app>-<service>:<horodatage>`, mon choix) tant que la copie existe ; tag retiré quand la copie est supprimée.

### Quand, dans une mise à jour

Dans `applyUpdate` → `pullAndApply`, seulement pour une mise à jour (pas une modification de réglages) :

1. Tirer les nouvelles images, passer le contrôle de vulnérabilités (inchangé ; l'app tourne encore).
2. Vérifier la place (règle ci-dessous). Pas assez : voir « Sans copie ».
3. Arrêter les conteneurs de l'app, copier, écrire le manifeste, poser les tags.
4. Recréer l'app avec la nouvelle version (inchangé).
5. Échec : les données d'avant sont remises **exactement quand** l'ancienne image et l'ancien Compose le sont aujourd'hui (`keepNewDefinition(err)` faux) : arrêter, remettre les données de la copie, remettre Compose, `.env` et images (existant), redémarrer l'ancienne version. Le compte rendu dit « remise à la version d'avant, données comprises ». Une app qui a démarré mais n'est jamais confirmée en bonne santé (`errUpNotConfirmed`) garde sa nouvelle version et ses données, comme aujourd'hui ; c'est le bouton qui sert alors (propriétaire, 2026-12-01 : ne pas jeter ce qu'une app qui tourne a écrit).

La copie d'avant d'une même app est remplacée seulement quand la nouvelle est complète.

Si la copie échoue (erreur d'écriture), on redémarre l'app telle qu'elle était et la mise à jour s'arrête avec l'erreur : jamais de mise à jour sans la copie promise.

Pendant la copie, l'app est listée comme occupée (`Begin` / opérations en cours), comme pendant une sauvegarde.

### Place sur le disque

Une copie n'est faite que si, après elle, il reste au moins **10 %** de libre sur **chaque** système de fichiers touché (celui de `/DATA/.recasaos` et celui des volumes Docker quand ils y sont copiés) (mon choix). La taille estimée est la taille pleine des dossiers (une copie par référence en prendra moins, on ne le sait pas d'avance). L'ancienne copie de l'app compte comme de la place qui sera rendue (mon choix).

### Sans copie

- **Nuit** : l'app n'est pas mise à jour cette nuit, la ligne du compte rendu dit « laissée telle quelle : pas assez de place pour la copie d'avant » (un nouvel état de ligne dans l'API, mon choix). Ça ne compte pas comme un échec (pas de mise en pause après deux nuits). La première nuit où ça arrive, une **alerte** une seule fois : « X n'est plus mis à jour la nuit : pas de place pour la copie d'avant » (propriétaire).
- **Réglage par app « Mettre à jour sans copie »** (propriétaire) : dans le menu de l'app, au propriétaire ; l'app se met alors à jour comme aujourd'hui, sans copie, la nuit comme au bouton. Désactivé par défaut.
- **Bouton « Mettre à jour »** : la confirmation dit qu'aucune copie ne sera faite et pourquoi ; le propriétaire choisit de mettre à jour quand même ou non (mon choix).
- **« Tout mettre à jour »** : la place est vérifiée pour chaque app **avant de commencer** ; s'il en manque pour certaines, une seule confirmation les nomme, avec le choix de les mettre à jour sans copie ou de les sauter (mon choix).

### Le bouton « Revenir à la version d'avant »

Dans le menu de l'app, au propriétaire seulement, tant qu'une copie complète existe. La confirmation dit la date de la mise à jour, la version à laquelle on revient, et que **tout ce que l'app a écrit depuis est perdu**. Effet : arrêter l'app, remettre données, Compose, `.env` et images, redémarrer. Une fois revenu, la copie est gardée : on peut revenir encore sur la même copie, avec le même avertissement (mon choix). L'app est marquée « revenue de la version V » (nouvel état par app, pas un compteur d'échecs) : la nuit ne la remet pas à jour tant qu'aucune version plus récente que V n'est sortie (mon choix). Une mise à jour au bouton remplace la copie comme d'habitude.

### Durée de vie

Une copie par app ; remplacée à la mise à jour suivante ; supprimée à la désinstallation de l'app. Pas d'expiration : une app qui ne se met plus à jour garde sa copie (accepté, mon choix) ; la taille de la copie est montrée dans le menu de l'app, avec un bouton pour la supprimer. Les copies d'une app désinstallée qui traînent sont supprimées au démarrage du service.

### Ce qui est dit

- Événement et ligne du journal de l'app : « copie d'avant mise à jour faite (taille, durée) ».
- Le compte rendu de nuit et celui de « Tout mettre à jour » disent si une copie a été faite, sautée ou remise.

## Ce qui est laissé au constructeur

- Les apps en mode Git se reconnaissent par `loadGitApp` et sont sautées.

- La forme exacte du manifeste et des routes (une lecture de l'état de la copie d'une app, une action de retour).
- Comment mesurer la taille sans tout relire deux fois.
- Le texte exact des confirmations, dans les quatre langues de l'interface (en, fr, pt_BR et les autres existantes).

## Non vérifié à ce stade

- Le comportement de `cp --reflink=auto` sur les montages mergerfs de `/DATA` (mergerfs peut ne pas transmettre le reflink : la copie serait alors pleine).
- Les apps dont un dossier monté est hors de `/DATA` (copie sur un autre système de fichiers, donc pleine).

## Ce qui a changé à la construction

- La copie se fait en Go, plus avec `cp` : elle ne suit jamais un lien et partage les blocs quand le système de fichiers le permet (btrfs, xfs). Les liens durs deviennent des fichiers séparés.
- Le Compose, le `.env` et le manifeste sauvegardés sont contrôlés par une empreinte rangée hors de `/DATA` (`/var/lib/casaos/before-update/<app>.sum`) avant d'être utilisés.
- Une mise à jour ou un retour arrière coupé (coupure de courant, arrêt du service) est repris au démarrage suivant (propriétaire, 2026-12-02 : « Oui, ajoute-la »).
- Pas de limite de taille pour les grosses apps (propriétaire, 2026-12-02 : « Pas de limite ») : la règle des 10 % et « Mettre à jour sans copie » suffisent.
