package backup

import (
	"crypto/md5"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

	"monodb-backup/config"
)

type rightNow struct {
	year   string
	month  string
	day    string
	hour   string
	minute string
	now    string
}

var dateNow rightNow

func dumpName(db string, rotation config.Rotation, buName string) string {
	backupAsTables := params.BackupAsTables && params.Database != "mongodb"
	if !rotation.Enabled {
		date := rightNow{
			year:  time.Now().Format("2006"),
			month: time.Now().Format("01"),
			now:   time.Now().Format("2006-01-02-150405"),
		}
		var name string
		if !backupAsTables || db == "mysql_users" {
			name = date.year + "/" + date.month + "/" + db + "-" + date.now
		} else {
			name = date.year + "/" + date.month + "/" + db + "/" + buName + "-" + date.now
		}
		return name
	} else {
		suffix := rotation.Suffix
		if !backupAsTables {
			switch suffix {
			case "day":
				return db + "-" + dateNow.day
			case "hour":
				return db + "-" + dateNow.hour
			case "minute":
				return db + "-" + dateNow.minute
			default:
				return db + "-" + dateNow.day
			}
		} else {
			if db == "mysql_users" {
				db = "mysql"
				buName = "mysql_users"
			}
			switch suffix { //TODO + db + "/" +
			case "day":
				return db + "/" + buName + "-" + dateNow.day
			case "hour":
				return db + "/" + buName + "-" + dateNow.hour
			case "minute":
				return db + "/" + buName + "-" + dateNow.minute
			default:
				return db + "/" + buName + "-" + dateNow.day
			}
		}
	}
}

func rotatedMarkerPath(db, targetID string) string {
	dir := "/tmp"
	if runtime.GOOS == "windows" {
		dir = os.TempDir()
		if pd := os.Getenv("ProgramData"); pd != "" {
			dir = filepath.Join(pd, "monodb-backup")
			_ = os.MkdirAll(dir, 0755)
		}
	}
	name := "monodb-rotated-" + db
	if targetID != "" {
		hash := md5.Sum([]byte(targetID))
		name += "-" + hex.EncodeToString(hash[:])
	}
	return filepath.Join(dir, name)
}

func updateRotatedTimestamp(db, targetID string) {
	timestamp := time.Now().Format(time.RFC3339)
	filename := rotatedMarkerPath(db, targetID)
	err := os.WriteFile(filename, []byte(timestamp), 0644)
	if err != nil {
		logger.Error("Failed to update rotated timestamp: " + err.Error())
	}
}

func isRotated(db, targetID string) bool {
	filename := rotatedMarkerPath(db, targetID)
	timestamp, err := os.ReadFile(filename)
	if err != nil {
		logger.Info("Failed to read rotated timestamp: " + err.Error())
		return false
	}
	timestampTime, err := time.Parse(time.RFC3339, string(timestamp))
	if err != nil {
		logger.Info("Failed to parse rotated timestamp: " + err.Error())
		return false
	}
	return timestampTime.Add(23 * time.Hour).After(time.Now())
}

func rotate(db, targetID string) (bool, string) {
	if isRotated(db, targetID) {
		return false, ""
	}
	t := time.Now()
	_, week := t.ISOWeek()
	date := rightNow{
		month: time.Now().Format("Jan"),
		day:   time.Now().Format("Mon"),
	}
	switch config.Parameters.Rotation.Period {
	case "month":
		yesterday := t.AddDate(0, 0, -1)
		if yesterday.Month() != t.Month() {
			return true, "Monthly/" + db + "-" + date.month
		}
	case "week":
		if date.day == "Mon" {
			return true, "Weekly/" + db + "-week_" + strconv.Itoa(week)
		}
	}
	return false, ""
}

func nameWithPath(name string) (newName string) {
	if !params.Rotation.Enabled {
		newName = name
	} else {
		suffix := params.Rotation.Suffix
		switch suffix {
		case "day":
			newName = "Daily/" + dateNow.day + "/" + name
		case "hour":
			newName = "Hourly/" + dateNow.day + "/" + dateNow.hour + "/" + name
		case "minute":
			newName = "Custom/" + dateNow.day + "/" + dateNow.hour + "/" + name
		default:
			newName = "Daily/" + name
		}
	}
	return
}
