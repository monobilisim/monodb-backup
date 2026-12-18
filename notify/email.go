package notify

import (
	"crypto/tls"
	"html"
	"monodb-backup/config"
	"strconv"
	"strings"

	"gopkg.in/gomail.v2"
)

var emailStruct = &config.Parameters.Notify.Email

// Email sends a plain alarm, such as the hourly uptime status. The end of a run is
// reported by SendRunReport.
func Email(subject string, message string, isError bool) error {
	if !emailStruct.Enabled {
		return nil
	}

	if emailStruct.OnlyOnError && !isError {
		return nil
	}

	c := emailStruct.Info
	if isError {
		c = emailStruct.Error
	}

	m := gomail.NewMessage()
	m.SetHeader("Subject", subject)
	// The message is plain text with one item per line. An HTML-only body would run
	// the lines together, so the HTML version keeps them with <br>.
	m.SetBody("text/plain", message)
	m.AddAlternative("text/html", strings.ReplaceAll(html.EscapeString(message), "\n", "<br>\n"))

	return sendMessage(c, m)
}

// sendMessage sends m with the SMTP server, sender and recipients of c.
func sendMessage(c config.EmailConfig, m *gomail.Message) error {
	port, _ := strconv.Atoi(c.SmtpPort)
	d := gomail.NewDialer(c.SmtpHost, port, c.Username, c.Password)
	if emailStruct.InsecureSkipVerify {
		d.TLSConfig = &tls.Config{InsecureSkipVerify: true}
	}
	m.SetHeader("From", c.From)
	m.SetHeader("To", addresses(c.To)...)
	return d.DialAndSend(m)
}

// addresses splits a comma separated list of email addresses.
func addresses(list string) []string {
	var to []string
	for _, a := range strings.Split(list, ",") {
		if a = strings.TrimSpace(a); a != "" {
			to = append(to, a)
		}
	}
	return to
}
