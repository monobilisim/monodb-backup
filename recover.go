package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"monodb-backup/backup"
	"monodb-backup/clog"
	"monodb-backup/config"
)

// isRecoveryCommand tells the recovery commands from a plain run, which takes flags only.
func isRecoveryCommand(args []string) bool {
	return len(args) > 1 && (args[1] == "find-deletes" || args[1] == "undelete" || args[1] == "restore")
}

func runRecovery(command string, args []string, configPath string) error {
	flags := flag.NewFlagSet("monodb-backup "+command, flag.ExitOnError)
	filePath := flags.String("config", configPath, "Path of the configuration file in YAML format")
	var common backup.RecoverOptions
	flags.StringVar(&common.DB, "db", "", "Database to recover")
	flags.StringVar(&common.Server, "server", "", "Host name of the server whose archived binary logs to use (default: the configured server)")
	flags.StringVar(&common.Memory, "memory", "256M", "Buffer pool of the temporary server")
	if command != "find-deletes" {
		flags.BoolVar(&common.Whole, "whole-dump", false, "Load the whole dump even if only some tables are needed; takes disk space for the whole database")
	}

	var do func(context.Context) error
	stamp := time.Now().Format("20060102-150405")
	switch command {
	case "find-deletes":
		table := flags.String("table", "", "Only this table")
		since := flags.String("since", "", "Start, as \"2006-01-02 15:04:05\" or \"15:04\" (default: 24 hours ago)")
		until := flags.String("until", "", "End, in the same format")
		minRows := flags.Int("min", 1, "Only transactions that deleted at least this many rows")
		limit := flags.Int("limit", 20, "Show at most this many, the biggest ones")
		do = func(ctx context.Context) error {
			opts := backup.FindOptions{Table: *table, MinRows: *minRows, Limit: *limit, Since: time.Now().Add(-24 * time.Hour)}
			var err error
			if *since != "" {
				if opts.Since, err = parseTime(*since); err != nil {
					return err
				}
			}
			if *until != "" {
				if opts.Until, err = parseTime(*until); err != nil {
					return err
				}
			}
			opts.RecoverOptions = common
			return backup.FindDeletes(ctx, opts, os.Stdout)
		}
	case "undelete":
		var opts backup.UndeleteOptions
		flags.StringVar(&opts.GTID, "gtid", "", "The transaction that deleted the rows, from find-deletes")
		flags.StringVar(&opts.Out, "out", "undelete-"+stamp+".sql", "File to write the INSERT statements to")
		flags.BoolVar(&opts.Apply, "apply", false, "Insert the rows into the live server; otherwise only report")
		flags.StringVar(&opts.User, "user", "", "User for -apply, with the password in MYSQL_PWD (default: remote.user)")
		flags.BoolVar(&opts.FireTriggers, "fire-triggers", false, "Apply even if the live tables have INSERT triggers")
		flags.BoolVar(&opts.AllowReplica, "allow-replica", false, "Apply even if the live server is a replica of another one")
		do = func(ctx context.Context) error {
			if opts.GTID == "" {
				return errors.New("-gtid is required")
			}
			opts.RecoverOptions = common
			return backup.Undelete(ctx, opts, os.Stdout)
		}
	case "restore":
		var opts backup.RestoreOptions
		to := flags.String("to", "", "Recover up to this time, as \"2006-01-02 15:04:05\" or \"15:04\"")
		flags.StringVar(&opts.Before, "before", "", "Recover up to right before this GTID")
		tables := flags.String("tables", "", "Only these tables, separated by commas")
		flags.StringVar(&opts.Out, "out", "restore-"+stamp+".sql.gz", "File to write the dump to")
		do = func(ctx context.Context) error {
			if *to != "" {
				var err error
				if opts.To, err = parseTime(*to); err != nil {
					return err
				}
			}
			if *tables != "" {
				opts.Tables = strings.Split(*tables, ",")
			}
			opts.RecoverOptions = common
			return backup.Restore(ctx, opts, os.Stdout)
		}
	}
	_ = flags.Parse(args) // exits on error
	if flags.NArg() > 0 {
		return errors.New("unexpected argument: " + flags.Arg(0))
	}

	config.ParseParams(filePath)
	clog.InitializeLogger()
	if t := config.Parameters.BackupType.Type; t == "minio" || t == "s3" {
		backup.InitializeS3Session()
	} else if t != "" {
		return errors.New("recovery supports s3, minio and local backups, not " + t)
	}
	// Ctrl-C has to stop the temporary server and remove its files.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return do(ctx)
}

func parseTime(s string) (time.Time, error) {
	now := time.Now()
	for _, layout := range []string{"15:04", "15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.Local), nil
		}
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("can't read the time %q, use \"2006-01-02 15:04:05\"", s)
}
