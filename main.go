package main

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"time"

	"monodb-backup/backup"
	"monodb-backup/clog"
	"monodb-backup/config"
	"monodb-backup/notify"

	"github.com/robfig/cron"
)

var Version = "dev"

func main() {
	var configPath string
	if runtime.GOOS == "windows" {
		configPath = "C:\\ProgramData\\monodb-backup\\monodb-backup.yml"
	} else {
		configPath = "/etc/monodb-backup.yml"
	}
	if isRecoveryCommand(os.Args) {
		if err := runRecovery(os.Args[1], os.Args[2:], configPath); err != nil {
			fmt.Fprintln(os.Stderr, "Error: "+err.Error())
			os.Exit(1)
		}
		return
	}
	printVersion := flag.Bool("version", false, "Prints version")
	filePath := flag.String("config", configPath, "Path of the configuration file in YAML format")
	binlogOnly := flag.Bool("binlog", false, "Archives the MariaDB binary logs written since the last run, instead of dumping databases")
	flag.Parse()
	if *printVersion {
		fmt.Println("monodb-backup " + Version)
		return
	}

	config.ParseParams(filePath)
	clog.InitializeLogger()
	// The run report attaches each run's log.
	clog.Logger.AddHook(notify.RunLog)

	logger := &clog.Logger

	if config.Parameters.Database == "mssql" {
		backup.InitializeMSSQL()
	}

	logger.Info("monodb-backup started.")

	if config.Parameters.Notify.UptimeAlarm {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()

		go func() {
			for range ticker.C {
				backup.SendHourlyUptimeStatus()
			}
		}()

	}

	if *binlogOnly {
		if err := initBinlogBackup(); err != nil {
			os.Exit(1)
		}
		return
	}

	if config.Parameters.RunEveryCron != "" {
		c := cron.New()
		if err := c.AddFunc(config.Parameters.RunEveryCron, initBackup); err != nil {
			logger.Fatal("Couldn't schedule backup job: " + err.Error())
		}
		c.Start()
		select {}
	} else {
		// backwards compatibility
		initBackup()
	}
	logger.Info("monodb-backup job finished.")
	// notify.SendAlarm("monodb-backup job finished.", false)
}

func initRun() {
	backup.ResetRunState()
	if config.Parameters.BackupType.Type == "minio" || config.Parameters.BackupType.Type == "s3" {
		backup.InitializeS3Session()
	}
}

func initBinlogBackup() error {
	initRun()
	return backup.BackupBinlogs()
}

func initBackup() {
	initRun()
	backup.Backup()
	if len(backup.FailedDBNames) > 0 && config.Parameters.Retry {
		backup.Retrying = true
		backup.Backup()
	}
	notify.SendSingleEntityAlarm()
}
