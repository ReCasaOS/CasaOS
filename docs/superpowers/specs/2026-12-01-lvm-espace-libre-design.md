# Stockage : voir l'espace libre d'un groupe LVM et l'utiliser (conception)

## Pourquoi

L'installeur d'Ubuntu Server met le système sur LVM par défaut et ne donne au volume racine qu'une partie du disque (souvent 100 Go, ou la moitié). Le reste est libre **dans le groupe de volumes**, pas dans le système de fichiers. L'onglet Stockage montre alors un système de 100 Go sur un disque de 1 To, sans dire où est le reste ni comment le prendre. La seule sortie aujourd'hui est la ligne de commande (`lvextend`, `resize2fs`).

Personne ne l'a demandé dans une issue : c'est une proposition (propriétaire, conversation du 2026-12-01).

## Décisions du propriétaire

- **Un petit lot, pas une gestion de LVM** : montrer l'espace non alloué sur le stockage concerné, et un bouton pour l'utiliser. Le panneau LVM complet attend une demande d'utilisateur (propriétaire, 2026-12-01).
- **Tout l'espace libre d'un coup**, pas de quantité à choisir (propriétaire, 2026-12-01).
- **Pas de XFS dans ce lot** : ext2/3/4 seulement, la ligne s'affiche sans bouton pour le reste (propriétaire, 2026-12-01).
- **Preuve du cas principal sur une VM Ubuntu Server installée depuis l'ISO**, système sur LVM (propriétaire, 2026-12-01).

## Ce qui existe déjà (relevé du code, 2026-12-01, `inkly/main`)

- **Aucune lecture de LVM.** `git grep -i -E 'lvm|mapper'` côté LocalStorage ne trouve que des commentaires, un message d'erreur RAID et `isMember` (`service/storage_devices.go`), qui range `LVM2_member` avec les membres d'un RAID ou d'un pool ZFS : un disque qui porte un groupe n'est pas proposé au formatage. Aucun appel à `lvs`, `vgs`, `pvs`. Côté CasaOS-UI : rien.
- **Un volume logique monté s'affiche déjà comme un volume ordinaire** (déduit du code, **jamais vu sur une box**) : `storageView.visit` descend tout l'arbre de `lsblk` quel que soit le `TYPE`, et rattache ce qui est monté au disque de départ. La taille montrée est celle du système de fichiers (`fssize`).
- **Le précédent à copier est le RAID, pas ZFS** : « il y a de la place, prends-la » existe déjà.
  - Service : `GrowRAIDFilesystem` (`service/raid_grow.go`) lance `resize2fs` par `raidRun`, pour ext2/3/4 seulement.
  - Route : `PostRAIDFilesystem` (`route/v1/disk.go`) marque le périphérique occupé dans `diskMap`, vide le cache de `lsblk` (`RemoveLSBLKCache`) et répond 409 quand ce n'est pas le moment.
  - Dashboard : `RaidStatus.vue` montre le bouton « Use the new space » quand `raidRoomLeft` dit que l'array est plus grand que son système de fichiers ; `disks.js` appelle la route avec un délai de 10 minutes ; `StorageManagerPanel.vue` joint les arrays aux cartes par chemin (`raidByPath`).
- **Appeler un outil externe** : `runZFS` (`service/zfs.go`) et `raidRun` lancent la commande en tableau d'arguments, sans shell, avec un délai, derrière une variable que les tests remplacent ; `exec.LookPath` dit si l'outil est là.
- **Qui a le droit** : le Gateway refuse à un compte de rôle `user` tout appel absent de `route/allowtable.go`. Les lectures du stockage y sont (`GET /v1/disks`, `/v1/disks/raid`, `/v1/disks/zfs`, `/v1/storage`), aucune écriture. Une nouvelle route d'écriture est donc **réservée à l'administrateur sans rien faire**. Une lecture n'y entre que si un écran d'un compte `user` la fait : les lectures du seul gestionnaire de stockage (`/v1/disks/zfs/io`, `/v1/disks/zfs/snapshots`) n'y sont pas, parce que ce gestionnaire ne s'ouvre que pour le propriétaire (`canWrite` dans `widgets/Disks.vue`).
- Le Gateway route déjà le préfixe `/v1/disks` : pas de changement de routage.
- **Module MCP** : `catalogue/classes.yaml` ne classe que les routes `/v2/local_storage/*` ; les routes `/v1/disks/*` n'y sont pas (relevé par `git grep`, à confirmer par le constructeur).

## Ce que ça fait

### Quand il n'y a pas de LVM, rien ne change

LocalStorage répond `available: false` (`reason` : `tools_missing` si `lvs` ou `vgs` est introuvable, `failed` si la commande échoue). lvm2 est installé sur beaucoup de boxes qui n'ont aucun groupe (ns3082152, en RAID logiciel) : la réponse est alors une liste vide, et l'arbre `lsblk` n'est lu que s'il y a un volume à y placer. Le dashboard n'affiche rien et ne relance rien. Un LocalStorage plus ancien répond **400** à une route qu'il n'a pas (pas 404) : le dashboard se tait aussi dans ce cas, comme pour `raid()`.

### Ce que la box lit

**`GET /v1/disks/lvm`** : un élément par volume logique.

| Champ | Sens |
|---|---|
| `path` | le périphérique du volume, tel que `lsblk` le nomme quand il le liste (c'est ainsi qu'un stockage nomme son volume), sinon tel que `lvs` le nomme |
| `name`, `group` | noms du volume et de son groupe |
| `size` | taille du volume, en octets |
| `group_free` | octets non alloués dans le groupe |
| `room` | octets que le volume gagnerait : `group_free` + ce que le système de fichiers n'occupe pas encore du volume |
| `extendable` | la box accepterait de l'étendre maintenant |
| `refusal` | sinon, pourquoi (un mot : voir « Refus ») |

Deux commandes, `LC_ALL=C`, délai de 10 s chacune :

- `vgs --reportformat json --units b --nosuffix -o vg_name,vg_size,vg_free,vg_attr`
- `lvs --reportformat json --units b --nosuffix -o lv_name,vg_name,lv_dm_path,lv_size,lv_attr,lv_layout,lv_role`

On lit le JSON, jamais la forme lisible. Les colonnes sont nommées avec `-o` pour que leur ordre ne dépende pas de la version.

**Relier un volume à sa carte** : on ne compare pas des noms (`/dev/mapper/ubuntu--vg-ubuntu--lv` contre `/dev/ubuntu-vg/ubuntu-lv`), on résout les deux chemins vers le périphérique réel (`/dev/dm-N`, `filepath.EvalSymlinks`) et on compare celui-là (mon choix). `lv_dm_path` est égal au chemin de `lsblk` (`/dev/mapper/<groupe>-<volume>`) sur Debian 12 et 13 et Ubuntu 22.04 et 24.04 (vérifié le 2026-12-01 dans un conteneur, groupe sur un périphérique `loop`).

### Ce que le dashboard montre

Sur la carte du stockage (`StorageItem.vue`), système compris, une ligne sous la barre d'occupation quand il y a de la place à prendre :

> **372 Go** non utilisés dans le groupe `ubuntu-vg` · [Utiliser cet espace]

- **La place à prendre** est `room`, calculée par la box. Son second terme est ce qui reste quand une extension s'est arrêtée à mi-chemin (voir plus bas).
- **Ce second terme ne se lit pas dans `lsblk`.** `fssize` y est toujours un peu sous la taille du périphérique (inodes, journal) : un volume sain de 100 Go montrerait 2 Go « à prendre » pour toujours. Le RAID s'en sort avec une marge d'un quart (`raidRoomLeft`), qui raterait une petite extension arrêtée à mi-chemin. Ici la box lit la taille exacte que le système de fichiers couvre (`dumpe2fs -h` : `Block count` × `Block size`) et la compare à celle du volume (mon choix). Pour un système de fichiers qui n'est pas ext2/3/4, ce terme vaut 0.
- La ligne ne s'affiche qu'à partir de **1 Go** (mon choix) : en dessous, c'est de l'arrondi d'allocation, pas un oubli.
- **Plusieurs volumes du même groupe montrent le même chiffre** : l'espace est commun. Le texte dit « dans le groupe », pas « sur ce disque », et étendre un volume le prend aux autres.
- **Un volume logique posé sur un array RAID** aurait deux boutons : l'array est plus grand que le système de fichiers à cause du groupe, pas après un changement de niveau, et le bouton « Use the new space » du RAID n'aurait rien à agrandir. Seul le bouton du groupe s'affiche.
- Pendant une extension, Format, Rename et Remove attendent, et inversement.
- Si `extendable` est faux, la ligne s'affiche **sans bouton**, avec la raison en une phrase : on dit où est la place même quand on ne sait pas la prendre.
- Le bouton ouvre une confirmation : « Le volume `ubuntu-lv` passera de 100 Go à 472 Go. Les données restent en place. **Cela ne s'annule pas** : un volume ne se réduit pas depuis ReCasaOS, et l'espace ne sera plus disponible pour d'autres volumes ou des instantanés LVM. »

### Étendre

**`POST /v1/disks/lvm/extend`**, corps `{"path": "<périphérique>"}`. Deux étapes, lancées par le service :

1. `lvextend -l +100%FREE <groupe>/<volume>`, seulement si le groupe a de l'espace libre ;
2. `resize2fs <périphérique>`, toujours.

- **En deux étapes, pas `lvextend -r`** (mon choix) : `-r` passe par `fsadm` sur les anciens lvm2 et par un autre code sur les récents, et son comportement quand on le relance n'est pas le même partout. `resize2fs` seul est déjà ce que fait le RAID.
- **Le volume reste monté et utilisable** : ext4 grandit en ligne.
- **La route ne croit rien de ce que dit le dashboard.** Elle relit `lvs` et `vgs` elle-même juste avant, retrouve le volume par son périphérique réel, et prend le nom du groupe et du volume **dans sa propre lecture**, jamais dans la requête. C'est la règle d'`EraseRefusal`.
- Pendant l'opération, le périphérique porte la marque que regardent le formatage et la suppression (`diskMap`), et une seule extension tourne à la fois sur la box : une seconde demande reçoit 409. Le cache de `lsblk` est vidé à la fin.
- Un chemin qui ne commence pas par `/dev/` est refusé avant toute lecture.
- La réponse est l'état relu du volume.

### Arrêt à mi-chemin

Si `lvextend` passe et que `resize2fs` échoue (ou que la box s'éteint entre les deux), le groupe n'a plus d'espace libre, mais le volume est plus grand que son système de fichiers. **Rien n'est perdu et rien n'est caché** : la place à prendre compte cet écart, donc la ligne et le bouton restent. Un nouvel appui saute l'étape 1 (plus rien à allouer) et relance `resize2fs`. L'erreur de la première tentative est montrée telle quelle.

### Refus

La route répond 409 avec un de ces mots, que le dashboard traduit ; `GET` les donne d'avance dans `refusal` :

| `refusal` | Cas |
|---|---|
| `nothing_to_use` | ni espace libre dans le groupe, ni écart entre volume et système de fichiers |
| `not_plain` | le volume n'est pas un volume simple (`lv_layout` autre que `linear`, ou `lv_role` autre que `public`) : en bandes, thin, cache, miroir, RAID LVM, instantané, origine d'instantané. Un volume en bandes prend de la place sur tous ses disques à la fois : ce que le groupe a de libre n'est pas ce qu'il gagnerait |
| `group_not_ready` | groupe partiel, exporté, en lecture seule ou partagé (`vg_attr`) |
| `not_mounted` | le volume n'est pas monté : pas de carte, donc pas de bouton |
| `filesystem` | système de fichiers autre que ext2, ext3, ext4 |
| `unreadable` | `dumpe2fs` n'a pas pu lire le système de fichiers : on ne sait pas si une extension s'est arrêtée à mi-chemin, et répondre « rien à prendre » la cacherait |
| `busy` | une opération tourne déjà sur ce périphérique |

Un chemin qui n'est pas un volume logique connu de `lvs` : 400.

## Sécurité et garde-fous

- **Réservé à l'administrateur** : ni la route d'écriture ni la lecture n'entrent dans `allowtable.go`. Seul le gestionnaire de stockage les appelle, et il ne s'ouvre que pour le propriétaire.
- **Aucune chaîne de la requête n'arrive dans une commande.** Le `path` sert à retrouver un volume dans la lecture de la box ; les arguments viennent de cette lecture. Pas de shell.
- **Aucune commande qui retire quelque chose** : ni `lvreduce`, ni `lvremove`, ni `pvmove`, ni `vgreduce`. Le lot ne sait qu'agrandir.
- **`lvextend` écrit les métadonnées du groupe en une fois** et `resize2fs` en ligne passe par le journal d'ext4 : une coupure laisse l'état « à mi-chemin » décrit plus haut (attendu d'après la documentation des deux outils, **non essayé**).

## Hors périmètre (non-objectifs)

- Créer, supprimer, réduire, renommer un volume ou un groupe ; ajouter un disque à un groupe ; instantanés ; thin pools.
- Agrandir le **volume physique** quand le disque a grandi sous lui (`growpart`, `pvresize`) : le cas d'une VM dont on a agrandi le disque. Ce lot ne voit que l'espace déjà dans le groupe.
- Un onglet ou un panneau LVM, la liste des volumes non montés, le détail des disques d'un groupe.
- Corriger le rattachement d'un groupe sur plusieurs disques à un seul disque dans la vue (trompeur aujourd'hui, mais hors du lot approuvé).
- Le widget de stockage du tableau de bord.

## Ce qui ferait échouer le projet même s'il « marche »

- Le bouton apparaît sur un volume qu'il ne fallait pas toucher (thin, origine d'instantané) et la box le casse.
- Une extension arrêtée à mi-chemin fait disparaître la ligne : l'espace est alors perdu pour quiconque ne connaît pas `resize2fs`.
- Une box sans LVM voit une erreur, un message ou un appel qui échoue en boucle.
- Le chiffre affiché ne correspond pas à ce que la carte gagne après l'appui.

## Contraintes

- lvm2 à supporter (hypothèse de versions, **à vérifier sur chaque distribution**) : 2.03.11 (Ubuntu 22.04), 2.03.16 (Debian 12, Ubuntu 24.04), plus récent sur Debian 13. `--reportformat json`, `lv_layout` et `lv_role` sont censés exister dans toutes ; le constructeur le confirme sur de vraies sorties avant d'écrire le parseur.
- Le service tourne en root : `lvs` et `lvextend` passent.
- `lvs` peut attendre un verrou : délai de 10 s en lecture, et une lecture qui échoue donne `available: false`, pas une erreur à l'écran.
- `resize2fs` peut durer des minutes sur un grand volume : le dashboard attend 10 minutes. Côté service, **ni `lvextend` ni `resize2fs` n'ont de délai**, comme les commandes du RAID (qui n'en ont pas non plus, contrairement à ce que disait la première version de ce document) : un `lvextend` tué pendant que le périphérique est suspendu le laisserait suspendu. Le revers : une commande bloquée garde la box « occupée » pour les extensions jusqu'au redémarrage du service.

## Comment (mon choix)

- **LocalStorage** : `service/lvm.go` (lecture, parseur, refus, extension) et deux handlers dans `route/v1/lvm.go`, déclarés dans `route/v1.go` à côté de ceux de ZFS. Le lanceur de commandes est une variable, comme `raidRun`.
- **CasaOS-UI** : `lvm()` et `extendLvm(path)` dans `src/service/disks.js` ; la jointure par chemin dans `StorageManagerPanel.vue` à côté de `raidByPath` ; la ligne et le bouton dans `StorageItem.vue`. Textes dans `en_US`, `fr_FR` et `pt_BR`.
- **CasaOS-Gateway** : rien. Une ligne de droits avait été écrite (CasaOS-Gateway#23) puis retirée : elle ouvrait une lecture qu'aucune session d'un compte `user` ne fait.

## À la charge du constructeur

- La forme exacte du JSON de `lvs`/`vgs` et la lecture de `vg_attr`.
- Le champ de la carte qui porte le chemin du volume (pour le RAID c'est `storage.disk`).
- Le libellé exact des textes et des raisons de refus.
- Confirmer que le module MCP n'a rien à classer.

## Tests et preuve

- **Jeux d'essai tirés de vraies sorties**, pas de la documentation : `lvs`, `vgs` et `lsblk -O -J -b` capturés sur une VM QEMU avec un **second disque** portant un groupe. Un groupe sur un périphérique `loop` ne convient pas : `LSBLK` écarte les `loop` de premier niveau.
- **Unitaires Go** : parseur ; table des refus (un cas par ligne du tableau) ; l'extension avec le lanceur remplacé : ordre des commandes, étape 1 sautée quand le groupe est plein, arguments pris dans la lecture et non dans la requête.
- **Unitaires Go, suite** : `room` sur un volume sain (0, malgré l'écart de `fssize`) et sur un volume étendu sans son système de fichiers.
- **Unitaires UI** : le seuil de 1 Go, ligne sans bouton quand `extendable` est faux, silence sur 400 et sur `available: false`.
- **Preuve sur la VM** : un fichier témoin avec sa somme de contrôle, extension depuis le dashboard, `df` qui grandit du chiffre annoncé à 2 % près (le chiffre compte des octets du volume, `df` retire les tables d'inodes), somme inchangée. Puis le cas à mi-chemin : `lvextend` à la main, le bouton doit rester et finir le travail.
- **Preuve du cas principal** : une VM Ubuntu Server installée depuis l'ISO avec les choix par défaut, ReCasaOS dessus, extension du volume racine depuis le dashboard, redémarrage, `df /` au chiffre annoncé.
- **Ce que ces preuves ne couvrent pas** : une coupure de courant entre les deux étapes, un groupe sur plusieurs disques, SnapRAID ou mergerfs posés sur un volume étendu (rien ne laisse penser qu'ils s'en soucient, non essayé).

## Ce qui a été essayé (2026-12-01)

- **Les sorties réelles** de `vgs`, `lvs`, `dumpe2fs` sur lvm2 2.03.11, 2.03.16 et 2.03.31 (Ubuntu 22.04 et 24.04, Debian 12 et 13) : même JSON partout, Debian 13 ajoutant `"log": []`. Elles sont les jeux d'essai du parseur.
- **Le code du service contre un vrai groupe**, dans un conteneur, sur un périphérique `loop` : extension complète demandée par le nom `/dev/<groupe>/<volume>`, seconde demande refusée (`nothing_to_use`), reprise d'une extension arrêtée à mi-chemin, refus d'un périphérique qui n'est pas un volume, fichier témoin de 50 Mo inchangé. `lvextend` relancé sans espace libre sort en erreur (code 5), ce qui confirme les deux étapes.
- **Pas essayé** : le `FSTYPE` de `lsblk` y manquait (pas d'udev dans un conteneur) et a été mis à la main pour cet essai ; les volumes thin, instantané, miroir et un groupe partiel ou exporté (le noyau de l'essai n'avait pas ces cibles : leurs valeurs viennent de lvs(8) et vgs(8)) ; la VM avec un second disque ; le système sur LVM ; le dashboard contre un vrai service.

## Preuve du cas principal (2026-12-01)

Une VM QEMU/KVM, disque de 40 Go, **Ubuntu Server 24.04.5 installé depuis l'ISO** (`ubuntu-24.04.5-live-server-amd64.iso`, somme vérifiée) par l'installation automatique **sans section `storage`**, donc avec le partitionnement par défaut de l'installeur. ReCasaOS installé par la commande de la dernière release, puis LocalStorage et l'interface remplacés par ceux de `main` (LocalStorage `27e9c56`, CasaOS-UI `64271bb`), parce qu'aucun des deux n'est encore taggé.

| | Avant | Après le bouton | Après redémarrage |
|---|---|---|---|
| Groupe `ubuntu-vg`, libre | 19,00 Gio | 0 | 0 |
| Volume `ubuntu-lv` | 19,00 Gio | 38,00 Gio | 38,00 Gio |
| `df /`, taille (octets) | 19 896 352 768 | 39 973 224 448 | 39 973 224 448 |
| Carte « System » | « 9.84 GB free of 18.53 GB » + « 19 GB unused in the volume group ubuntu-vg » + bouton | « 27.78 GB free of 37.23 GB », plus de ligne | idem |

- L'installeur d'Ubuntu a bien donné la moitié du disque au volume racine : c'est le cas décrit en tête de ce document.
- Le bouton, la confirmation et l'extension ont été faits **depuis le dashboard, dans un navigateur**, compte propriétaire : `GET /v1/disks/lvm` 200, `POST /v1/disks/lvm/extend` 200, puis relecture. Le système est resté en service pendant l'opération (c'est son propre volume racine).
- `df /` a gagné 20 076 871 680 octets pour 20 401 094 656 annoncés (98,4 %, l'écart étant les tables d'inodes).
- Fichier témoin de 200 Mo : somme inchangée après l'extension et après le redémarrage. `e2fsck -n` : propre. Les services tournent après le redémarrage.
- `lsblk` y donne bien le type de système de fichiers (udev), ce qui manquait à l'essai en conteneur.

**Toujours pas essayé** : une VM avec un second disque en LVM, une coupure entre les deux étapes sur une vraie machine, les volumes thin, instantané ou miroir, un groupe partiel ou exporté, une box ARM.

**Vu en passant, hors du lot** : `/boot` s'affiche comme un second stockage marqué « OS » sur cette installation.

## Composants et livraison

LocalStorage (nouveau tag), CasaOS-UI (nouveau tag), puis une release de l'installeur. L'ordre n'a pas d'importance : chacun se tait sans l'autre.

## Questions au propriétaire — réponses (2026-12-01 : les trois recommandations validées)

1. **Tout prendre, ou choisir une quantité ?** Ma recommandation : tout prendre. C'est un bouton et une phrase ; choisir une quantité demande un champ, des bornes et une validation, pour un public qui ne connaît pas LVM. Celui qui garde de l'espace pour des instantanés connaît `lvextend`, et la confirmation le prévient.
2. **XFS dans ce lot ?** Ma recommandation : non. Les installeurs d'Ubuntu et de Debian mettent ext4 ; XFS demande `xfs_growfs` sur le point de montage et un jeu d'essai de plus. La ligne s'affiche quand même, sans bouton.
3. **Qui fournit une box avec le système sur LVM ?** ns3082152 est en RAID logiciel, sans LVM. Sans une installation d'Ubuntu Server par défaut (une VM installée depuis l'ISO suffit), le cas principal reste déduit du code.
