[![Contributors][contributors-shield]][contributors-url]
[![Forks][forks-shield]][forks-url]
[![Stargazers][stars-shield]][stars-url]
[![Issues][issues-shield]][issues-url]
[![GPL License][license-shield]][license-url]

[![Readme in English](https://img.shields.io/badge/Readme-English-blue)](README.md)
[![Readme in Turkish](https://img.shields.io/badge/Readme-Turkish-red)](README.tr.md)

<div align="center"> 
<a href="https://mono.tr/">
  <img src="https://r2.mono.tr/logo/Mono-Logo.svg" width="340"/>
</a>

<h2 align="center">monodb-backup</h2>
<b>monodb-backup</b> is a tool for backing up MySQL, PostgreSQL and MongoDB databases.
</div>

---

## Table of Contents

- [Table of Contents](#table-of-contents)
- [Features](#features)
- [Usage](#usage)
- [Dependencies](#dependencies)
- [Configuration](#configuration)
- [Building](#building)
- [License](#license)

---

## Features

- Backs up and encrypts all databases or a custom list of databases.
- Supports local backups and cloud storage options like S3 or Minio.
- Option to remove old local backups for efficient storage management.
- Provides notifications through email for monitoring backups.

---

## Usage

1. Configure monodb-backup by editing the config file (default is `/etc/monodb-backup.yml` )

2. Run the backup using the following command as the postgres user:

```
monodb-backup
```

Backups will be created for each database based on the configuration. For local backups, ensure that you define a backup folder with appropriate permissions.

### Point-in-time recovery (MariaDB and MySQL)

Works with a single server, a replica and Galera. The server needs `log_bin`, `binlog_format = ROW` (the default is `MIXED` in MariaDB and `STATEMENT` in MySQL before 5.7.7: deletes logged as statements can't be found) and, on a replica or a Galera node, `log_slave_updates`.

Set `mysql.binlogPosition: true` so that every dump holds its binary log position, and archive the binary logs every few minutes:

```
*/5 * * * * monodb-backup -binlog
```

Closed binary logs are stored as `Binlog/<server>/<log>-<start time>.gz` (`.7z` with `archivePass`), locally or on S3/Minio. `rotation` doesn't cover them: `mysql.binlogKeepDays` deletes older ones, and has to be longer than the age of the oldest dump you want to recover from. The run fails and notifies when binary logs were purged before they were archived. `remote.host` has to be one server, not a load balancer.

No separate server is needed to recover. The commands below start a temporary server on the machine they run on, with a local socket only and at low priority, and remove it afterwards. That machine needs the server package of the same version as the live server. The disk space it takes in `mysql.binlogWorkDir` depends on what is recovered, not on the size of the database:

- `undelete` on MariaDB, without `ON DELETE CASCADE` or `SET NULL` on the table: the binary log of the accident and the deleted rows.
- `undelete` otherwise, and always on MySQL: twice the affected tables, those that the cascade reaches included. The dump is read to its end, but only the rows of these tables are loaded.
- `restore -tables`: about one and a half times these tables.
- `restore` of the whole database: about one and a half times the database.

Add about 5 GB for the temporary server, the binary logs, which are unpacked about 1 GB at a time, and a reserve of 2 GB. A command doesn't start when there is less, and stops when the disk has less than 1 GB left. If the binary logs can't be replayed for some tables only, `-whole-dump` loads everything.

```
monodb-backup find-deletes -db shop -since "14:00"             # which transaction was it?
monodb-backup undelete -db shop -gtid 1-1-179                  # find its rows, change nothing
MYSQL_PWD=... monodb-backup undelete -db shop -gtid 1-1-179 -apply -user root
monodb-backup restore -db shop -to "2026-12-29 14:30:00"       # the database at a time, as a dump
monodb-backup restore -db shop -before 1-1-180 -tables orders  # after a DROP or TRUNCATE
```

`undelete` also finds the rows that `ON DELETE CASCADE` removed, which the binary log doesn't hold. With `-apply` it adds only rows that are missing, in small transactions and without locking tables, so later changes are kept; until it is done, a row can be visible before the rows that refer to it. It doesn't undo an `UPDATE`, or references set to NULL by a foreign key, and needs a primary key on each table. It stops when the tables have INSERT triggers, unless `-fire-triggers` is given, and when the live server is a replica: load the file it wrote into the primary then.

On MySQL, `find-deletes` shows `<log>:<position>` in place of the GTID when `gtid_mode` is off, and the statement only with `binlog_rows_query_log_events = ON`. Each dump takes a short global read lock there, to read its position.

MySQL 5.5, 5.6 and 5.7 work too. Their `mysqldump` turns characters of 4 bytes, like emoji, into `?` by default, so all dumps are made in `utf8mb4` there, unless `my.cnf` sets another character set than `utf8`. The `mysqlbinlog` of 5.5 can't fetch binary logs from a server, so there monodb-backup has to run as root on the database server itself.

It also works with `backupAsTables`, and suits big databases better: only the dumps of the tables that are needed are read. Each table is dumped at a moment of its own, so the binary logs are replayed in steps until all of them are at the same point. With `binlogPosition` set, tables are therefore dumped in the order of their foreign keys, and views last. Dumps that were made in another order may need an older dump of the parent table, and the command says so when there is none.

Tables whose foreign keys change the ones to recover (`CASCADE` or `SET NULL`) are loaded too, and count for the disk space. When foreign keys go in a circle, `undelete` finds the rows but can't add those that need each other; it says so, and the file it wrote can be loaded with `foreign_key_checks = 0`.

A dump that broke off is not used, the one before it is. The user for the backups needs `EXECUTE` too when views call functions, or the dump breaks off there.

---

## Dependencies

- p7zip
- mongodb-database-tools and mongosh (for MongoDB)

---

## Configuration

The configuration file is in YAML format. The available options are:

- `backupDestination` - Local backup folder path
- `databases` - List of database names to back up, if empty all databases are backed up
- `removeLocal` - Remove old local backups if true
- `archivePass` - Password to use for encrypting backups with 7z
- `s3` - S3 configuration for backups
- `minio` - Minio configuration for backups
- `notify` - Email and webhook url notification configuration. At the end of each run, email sends one HTML report: the status, size and files of each database, disk usage and errors, with the run's log attached. It goes to the `info` recipients, and also to the `error` recipients when the run had errors; with `onlyOnError`, a run without errors sends none. `language` sets the report's language (`en` or `tr`), and `logoDir` the folder holding `mono-icon.png` and `mono-full.png` for its header and footer
- `mysql` - Point-in-time recovery settings for MariaDB and MySQL
- `log` - Logging configuration

See `config/config.sample.yml` for an example configuration file.

---

## Building

To build monodb-backup:

```
CGO_ENABLED=0 go build -ldflags '-extldflags "-static"'
```

---

## License

monodb-backup is GPL-3.0 licensed. See [LICENSE](LICENSE) file for details.

[contributors-shield]: https://img.shields.io/github/contributors/monobilisim/monodb-backup.svg?style=for-the-badge
[contributors-url]: https://github.com/monobilisim/monodb-backup/graphs/contributors
[forks-shield]: https://img.shields.io/github/forks/monobilisim/monodb-backup.svg?style=for-the-badge
[forks-url]: https://github.com/monobilisim/monodb-backup/network/members
[stars-shield]: https://img.shields.io/github/stars/monobilisim/monodb-backup.svg?style=for-the-badge
[stars-url]: https://github.com/monobilisim/monodb-backup/stargazers
[issues-shield]: https://img.shields.io/github/issues/monobilisim/monodb-backup.svg?style=for-the-badge
[issues-url]: https://github.com/monobilisim/monodb-backup/issues
[license-shield]: https://img.shields.io/github/license/monobilisim/monodb-backup.svg?style=for-the-badge
[license-url]: https://github.com/monobilisim/monodb-backup/blob/master/LICENSE
