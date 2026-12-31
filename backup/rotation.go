package backup

import (
	"crypto/md5"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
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

// dueCopies holds, by marker path, the copy that rotate called for of a database that is dumped
// table by table. The marker is written after its first file, but the others are due as well.
var dueCopies = map[string]string{}

// rotatedCopy tells whether the dump stored at dst is also to be kept as a weekly or monthly
// copy, and under which name. db is what the marker and the copy are named after.
func rotatedCopy(db, dst, targetID string) (bool, string) {
	file, ext := splitDumpName(dst)
	if !params.BackupAsTables || params.Database == "mongodb" || db == "mysql" || db == "mysql_users" {
		due, name := rotate(db, targetID)
		return due, name + ext
	}
	marker := rotatedMarkerPath(db, targetID)
	name, known := dueCopies[marker]
	if !known {
		var due bool
		if due, name = rotate(db, targetID); !due {
			return false, ""
		}
		dueCopies[marker] = name
	}
	dir, copyName, _ := strings.Cut(name, "/")
	return true, dir + "/" + db + "/" + file + strings.TrimPrefix(copyName, db) + ext
}

// splitDumpName splits the file name in path into what comes before the day, hour or minute
// that dumpName ends it with, and its extension. A .meta file has no such day.
func splitDumpName(path string) (file, ext string) {
	base := path[strings.LastIndex(path, "/")+1:]
	stamp := dateNow.day
	switch params.Rotation.Suffix {
	case "hour":
		stamp = dateNow.hour
	case "minute":
		stamp = dateNow.minute
	}
	if i := strings.LastIndex(base, "-"+stamp+"."); i >= 0 {
		return base[:i], base[i+1+len(stamp):]
	}
	ext = filepath.Ext(base)
	return strings.TrimSuffix(base, ext), ext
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
