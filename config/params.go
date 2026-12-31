package config

import (
	"encoding/base64"
	"log"
	"os"

	"github.com/spf13/viper"
)

type Params struct {
	BackupDestination string
	Database          string
	Databases         []string
	Exclude           []string
	Format            string // 7z, gz, default gz(pg_dump -Fc option - no further compression)
	BackupAsTables    bool
	RemoveLocal       bool
	ArchivePass       string
	CtxCancel         uint8
	Base64            bool // Remote.Host, Remote.User, Remote.Password, Target.Host, Target.Password
	Rotation          Rotation
	Remote            Remote
	Oracle            Oracle
	MySQL             MySQL
	RunEveryCron      string
	BackupType        BackupType
	Retry             bool
	PartSize          int64
	Notify            struct {
		UptimeAlarm      bool
		UptimeStartLimit int
		Email            struct {
			Enabled            bool
			OnlyOnError        bool
			InsecureSkipVerify bool
			Language           string // of the run report: en or tr; en if empty
			LogoDir            string // folder holding mono-icon.png and mono-full.png for the run report
			Info               EmailConfig
			Error              EmailConfig
		}
		Webhook Webhook
	}
	Log  LoggerParams
	Fqdn string
}

type BackupType struct {
	Type string
	Info []BackupTypeInfo
}

type BackupTypeInfo struct {
	Endpoint           string
	Region             string
	Bucket             string
	Path               string
	AccessKey          string
	SecretKey          string
	Secure             bool
	InsecureSkipVerify bool
	Targets            []Target
}

type Target struct {
	User  string
	Flags string
	Host  string
	Port  string
	Path  string
}

type Rotation struct {
	Enabled bool
	Period  string // week or month
	Suffix  string // day db-monday.sql.7z - hour db-monday-15.sql.7z - minute db-monday-15-24.sql.7z
	Keep    Keep
}

type Keep struct {
	Daily   int
	Weekly  int
	Monthly int
}

type Remote struct {
	IsRemote bool
	Host     string
	Port     string
	User     string
	Password string
}

type Oracle struct {
	Directory string // Oracle DIRECTORY object expdp writes the raw dump to; DATA_PUMP_DIR if empty
}

type MySQL struct {
	BinlogPosition bool   // record the binary log position in dumps, for point-in-time recovery
	BinlogWorkDir  string // where -binlog keeps its state and recovery its temporary server; /var/lib/monodb-backup if empty
	BinlogKeepDays int    // delete archived binary logs older than this; never if 0
}

type Webhook struct {
	Enabled          bool
	OnlyOnError      bool
	ServerIdentifier string
	Info             []string
	Error            []string
}

type EmailConfig struct {
	SmtpHost string
	SmtpPort string
	From     string
	Username string
	Password string
	To       string
}

type LoggerParams struct {
	Level      string
	File       string
	MaxSize    int
	MaxBackups int
	MaxAge     int
}

var Parameters Params

func decodeB64Vars() {
	if Parameters.Base64 {
		remoteHost, err := base64.StdEncoding.DecodeString(Parameters.Remote.Host)
		if err != nil {
			log.Fatalf("Unable to decode Base64 encoded credential, %v\n", err)
			return
		}
		remoteUser, err := base64.StdEncoding.DecodeString(Parameters.Remote.User)
		if err != nil {
			log.Fatalf("Unable to decode Base64 encoded credential, %v\n", err)
			return
		}
		remotePassword, err := base64.StdEncoding.DecodeString(Parameters.Remote.Password)
		if err != nil {
			log.Fatalf("Unable to decode Base64 encoded credential, %v\n", err)
			return
		}
		Parameters.Remote.Host = string(remoteHost)
		Parameters.Remote.User = string(remoteUser)
		Parameters.Remote.Password = string(remotePassword)

		if Parameters.BackupType.Type == "minio" || Parameters.BackupType.Type == "s3" {
			for i, target := range Parameters.BackupType.Info {
				targetHost, err := base64.StdEncoding.DecodeString(target.Endpoint)
				if err != nil {
					log.Fatalf("Unable to decode Base64 encoded credential, %v\n", err)
					return
				}

				targetPassword, err := base64.StdEncoding.DecodeString(target.SecretKey)
				if err != nil {
					log.Fatalf("Unable to decode Base64 encoded credential, %v\n", err)
					return
				}
				Parameters.BackupType.Info[i].Endpoint = string(targetHost)
				Parameters.BackupType.Info[i].SecretKey = string(targetPassword)
			}
		}
	}
}

func ParseParams(configFile *string) {
	filePath := configFile

	if _, err := os.Stat(*filePath); os.IsNotExist(err) {
		log.Fatalf("Configuration file: %s does not exist, %v\n", *filePath, err)
		return
	}

	viper.SetConfigFile(*filePath)
	viper.SetConfigType("yaml")

	if err := viper.ReadInConfig(); err != nil {
		log.Fatalf("Error reading config file, %v\n", err)
		return
	}

	err := viper.Unmarshal(&Parameters)
	if err != nil {
		log.Fatalf("Unable to decode config into struct, %v\n", err)
		return
	}

	if Parameters.CtxCancel == 0 {
		Parameters.CtxCancel = 12
	}

	decodeB64Vars()

	if Parameters.PartSize == 0 {
		Parameters.PartSize = 64
	}
	Parameters.Fqdn, _ = os.Hostname()
}
