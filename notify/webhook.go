package notify

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"monodb-backup/clog"
	"monodb-backup/config"
)

var webhookStruct *config.Webhook = &config.Parameters.Notify.Webhook
var logger *clog.CustomLogger = &clog.Logger

var FailedDBList []string
var SuccessfulDBList []string

// SendSingleEntityAlarm sends the run's report: the failures, then the successes.
// SendAlarm checks whether email and the webhook are enabled.
func SendSingleEntityAlarm() {
	if len(FailedDBList) != 0 {
		SendAlarm("Failed to backup the following databases:\n- "+strings.Join(FailedDBList, "\n- "), true)
		// After a failure the webhook gets the success list as well, even with onlyOnError,
		// so its report is complete. The setting is restored for the next scheduled run.
		onlyOnError := webhookStruct.OnlyOnError
		webhookStruct.OnlyOnError = false
		defer func() { webhookStruct.OnlyOnError = onlyOnError }()
	}
	if len(SuccessfulDBList) != 0 {
		SendAlarm("Successfully backed up the following databases:\n- "+strings.Join(SuccessfulDBList, "\n- "), false)
	}
}

func SendAlarm(message string, isError bool) {
	var subject string
	if isError {
		subject = "Error"
	} else {
		subject = "Success"
	}
	err := Email("Database Backup "+subject, message, isError)
	if err != nil {
		logger.Error("Couldn't send mail. Error: " + err.Error())
	}

	if !webhookStruct.Enabled || (webhookStruct.OnlyOnError && !isError) {
		return
	}
	db := func() string {
		switch config.Parameters.Database {
		case "postgresql":
			return "PostgreSQL"
		case "mysql":
			return "MySQL"
		case "mongodb":
			return "MongoDB"
		case "mssql":
			return "MSSQL"
		case "oracle":
			return "Oracle"
		default:
			return "PostgreSQL"
		}
	}()

	identifier := "[ " + db + " - " + webhookStruct.ServerIdentifier + " ] "

	if isError {
		message = identifier + "[:red_circle:] " + message
		for _, hook := range webhookStruct.Error {
			sendAlarm(hook, message)
		}
	} else {
		message = identifier + "[:check:] " + message
		for _, hook := range webhookStruct.Info {
			sendAlarm(hook, message)
		}
	}
}

func sendAlarm(webhook, message string) {
	values := map[string]string{"text": message}
	jsonData, err := json.Marshal(values)

	if err != nil {
		logger.Error("Couldn't parse to json\n" + err.Error())
		return
	}

	resp, err := http.Post(webhook, "application/json",
		bytes.NewBuffer(jsonData))

	if err != nil {
		logger.Error("Couldn't send message to " + "webhook" + "\n" + err.Error())
		return
	}

	defer func() {
		_ = resp.Body.Close()
	}()

	var res map[string]any

	err = json.NewDecoder(resp.Body).Decode(&res)
	if err != nil {
		logger.Error("Couldn't parse response from json\n" + err.Error())
		return
	}
}
