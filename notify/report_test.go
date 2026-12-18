package notify

import (
	"bufio"
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"monodb-backup/config"
)

func TestDBResultStatus(t *testing.T) {
	tests := []struct {
		name string
		r    DBResult
		want dbStatus
	}{
		{"local dump", DBResult{Files: 1}, dbOK},
		{"dump failed", DBResult{DumpError: "exit status 1"}, dbFailed},
		{"some tables failed", DBResult{FailedTables: []string{"a"}, TablesDumped: 3}, dbPartial},
		{"every table failed", DBResult{FailedTables: []string{"a", "b"}, TablesDumped: 0}, dbFailed},
		{"uploaded everywhere", DBResult{Uploads: []Upload{{Done: 2, Total: 2}, {Done: 2, Total: 2}}}, dbOK},
		{"one target missed a file", DBResult{Uploads: []Upload{{Done: 2, Total: 2}, {Done: 1, Total: 2}}}, dbPartial},
		{"one target got nothing", DBResult{Uploads: []Upload{{Done: 1, Total: 1}, {Done: 0, Total: 1}}}, dbPartial},
		{"no target got anything", DBResult{Uploads: []Upload{{Done: 0, Total: 1}, {Done: 0, Total: 1}}}, dbFailed},
	}
	for _, test := range tests {
		if got := test.r.status(); got != test.want {
			t.Errorf("%s: status = %d, want %d", test.name, got, test.want)
		}
	}
}

func TestRunStatus(t *testing.T) {
	ok, failed := DBResult{Name: "a", Files: 1}, DBResult{Name: "b", DumpError: "boom"}
	tests := []struct {
		name string
		r    runReport
		want runStatus
	}{
		{"clean", runReport{DBs: []DBResult{ok}}, runOK},
		{"errors logged, every db backed up", runReport{DBs: []DBResult{ok}, ErrorCount: 2}, runWarning},
		{"a db failed", runReport{DBs: []DBResult{ok, failed}, ErrorCount: 1}, runFailed},
		{"no db, errors", runReport{ErrorCount: 1}, runFailed},
	}
	for _, test := range tests {
		if got := test.r.status(); got != test.want {
			t.Errorf("%s: status = %d, want %d", test.name, got, test.want)
		}
	}
}

func TestRecordDBReplacesRetriedDB(t *testing.T) {
	StartRun()
	t.Cleanup(func() { RunLog.stop() })
	RecordDB(DBResult{Name: "a", DumpError: "boom"})
	RecordDB(DBResult{Name: "b", Files: 1})
	RecordDB(DBResult{Name: "a", Files: 1})
	r := finishRun()
	if len(r.DBs) != 2 || r.DBs[0].Name != "a" || r.DBs[0].DumpError != "" || r.DBs[0].attempts != 2 {
		t.Fatalf("dbs after retry = %+v, want a (retried, ok) then b", r.DBs)
	}
}

func TestRecordDBReadsFileSizes(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "shop", "shop_orders-Mon.sql.7z")
	b := filepath.Join(dir, "shop", "shop.meta")
	writeFile(t, a, strings.Repeat("x", 1500))
	writeFile(t, b, "utf8")
	StartRun()
	t.Cleanup(func() { RunLog.stop() })
	RecordDB(DBResult{Name: "shop", Paths: []string{a, b}})
	r := finishRun()
	got := r.DBs[0]
	if got.Bytes != 1504 || got.Files != 2 || got.dir != filepath.Join(dir, "shop") {
		t.Fatalf("recorded %d bytes, %d files in %q; want 1504, 2, %q", got.Bytes, got.Files, got.dir, filepath.Join(dir, "shop"))
	}
}

func TestCommonDir(t *testing.T) {
	got := commonDir([]string{"/b/Daily/Mon/shop", "/b/Daily/Mon/crm", "/b/Daily/Mon"})
	if got != "/b/Daily/Mon" {
		t.Fatalf("commonDir = %q, want /b/Daily/Mon", got)
	}
	if got := commonDir([]string{"/b/Daily/Mon", "/b/Weekly"}); got != "/b" {
		t.Fatalf("commonDir = %q, want /b", got)
	}
}

func TestRunLogKeepsOnlyTheRun(t *testing.T) {
	l := logrus.New()
	l.SetOutput(io.Discard)
	l.AddHook(RunLog)

	l.Error("before the run")
	RunLog.start()
	l.Info("dumping shop")
	for i := range maxShownErrors + 5 {
		l.Error("failure " + strconv.Itoa(i))
	}
	log, errors, count := RunLog.stop()
	l.Error("after the run")

	if strings.Contains(string(log), "before the run") || strings.Contains(string(log), "after the run") {
		t.Fatalf("log holds lines from outside the run:\n%s", log)
	}
	if !strings.Contains(string(log), "INFO  dumping shop") {
		t.Fatalf("log misses the run's info line:\n%s", log)
	}
	if count != maxShownErrors+5 || len(errors) != maxShownErrors {
		t.Fatalf("got %d errors, %d kept; want %d, %d", count, len(errors), maxShownErrors+5, maxShownErrors)
	}
}

func TestReportTextIsComplete(t *testing.T) {
	for _, text := range []reportText{textEN, textTR} {
		v := reflect.ValueOf(text)
		for i := range v.NumField() {
			f := v.Type().Field(i)
			if f.IsExported() && f.Type.Kind() == reflect.String && v.Field(i).String() == "" {
				t.Errorf("%s: %s is empty", text.lang, f.Name)
			}
		}
	}
}

func TestReportFormatting(t *testing.T) {
	tests := []struct{ got, want string }{
		{textTR.size(3 * 1024 * 1024 * 1024), "3,0 GB"},
		{textEN.size(1536), "1.5 KB"},
		{textEN.size(512), "512 B"},
		{textTR.count(1234567), "1.234.567"},
		{textEN.count(1234), "1,234"},
		{textEN.count(999), "999"},
		{textTR.duration(45 * time.Second), "45 sn"},
		{textTR.duration(5*time.Minute + 3*time.Second), "5 dk 3 sn"},
		{textEN.duration(2*time.Hour + 7*time.Minute), "2 h 7 min"},
		{textTR.weekday(time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)), "Cuma"},
	}
	for _, test := range tests {
		if test.got != test.want {
			t.Errorf("got %q, want %q", test.got, test.want)
		}
	}
}

func TestReportRecipients(t *testing.T) {
	old := config.Parameters.Notify.Email
	t.Cleanup(func() { config.Parameters.Notify.Email = old })
	info := config.EmailConfig{SmtpHost: "smtp", To: "customer@example.com"}
	ops := config.EmailConfig{SmtpHost: "smtp", To: "ops@example.com"}

	tests := []struct {
		name        string
		info, err   config.EmailConfig
		onlyOnError bool
		isError     bool
		want        []string
	}{
		{"success", info, ops, false, false, []string{"customer@example.com"}},
		{"failure", info, ops, false, true, []string{"customer@example.com", "ops@example.com"}},
		{"failure, same settings for both", info, info, false, true, []string{"customer@example.com"}},
		{"success, onlyOnError", info, ops, true, false, nil},
		{"failure, onlyOnError", info, ops, true, true, []string{"customer@example.com", "ops@example.com"}},
		{"failure, no info mail set up", config.EmailConfig{}, ops, false, true, []string{"ops@example.com"}},
	}
	for _, test := range tests {
		config.Parameters.Notify.Email.Info = test.info
		config.Parameters.Notify.Email.Error = test.err
		config.Parameters.Notify.Email.OnlyOnError = test.onlyOnError
		var got []string
		for _, c := range reportRecipients(test.isError) {
			got = append(got, c.To)
		}
		if !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: recipients = %v, want %v", test.name, got, test.want)
		}
	}
}

func TestReportEscapesNames(t *testing.T) {
	r := &runReport{
		Host:  "db01",
		Start: time.Now().Add(-time.Minute),
		End:   time.Now(),
		DBs:   []DBResult{{Name: "<script>alert(1)</script>", DumpError: "a < b & c"}},
	}
	m, err := newReportMessage(r, &textEN, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var raw strings.Builder
	if _, err := m.WriteTo(&raw); err != nil {
		t.Fatal(err)
	}
	html := sentPart(t, raw.String(), ofType("text/html"))
	if strings.Contains(html, "<script>") || !strings.Contains(html, "&lt;script&gt;") {
		t.Fatal("database name is not escaped in the HTML report")
	}
	if strings.Contains(html, "ZgotmplZ") {
		t.Fatal("the template rejected a value as unsafe")
	}
}

// TestSendRunReport sends a run report through a fake SMTP server and checks what arrives.
func TestSendRunReport(t *testing.T) {
	oldEmail, oldParams := config.Parameters.Notify.Email, config.Parameters
	t.Cleanup(func() {
		config.Parameters = oldParams
		config.Parameters.Notify.Email = oldEmail
	})
	server := startFakeSMTP(t)
	host, port, _ := net.SplitHostPort(server.addr)
	logos := t.TempDir()
	writeFile(t, filepath.Join(logos, iconFile), "icon-bytes")
	backups := t.TempDir()
	shopDump := filepath.Join(backups, "Daily", "Fri", "shop-Fri.sql.7z")
	writeFile(t, shopDump, strings.Repeat("x", 2048))

	config.Parameters.Database = "mysql"
	config.Parameters.Fqdn = "db01"
	config.Parameters.Notify.Email = oldEmail
	config.Parameters.Notify.Email.Enabled = true
	config.Parameters.Notify.Email.Language = "tr"
	config.Parameters.Notify.Email.LogoDir = logos
	config.Parameters.Notify.Email.Info = config.EmailConfig{SmtpHost: host, SmtpPort: port, From: "backup@example.com", To: "customer@example.com"}
	config.Parameters.Notify.Email.Error = config.EmailConfig{SmtpHost: host, SmtpPort: port, From: "backup@example.com", To: "ops@example.com, oncall@example.com"}

	l := logrus.New()
	l.SetOutput(io.Discard)
	l.AddHook(RunLog)
	StartRun()
	l.Info("MySQL backup started. DB: shop")
	l.Error("Couldn't back up crm - Error: exit status 2")
	RecordDB(DBResult{Name: "shop", Paths: []string{shopDump}})
	RecordDB(DBResult{Name: "crm", DumpError: "exit status 2"})
	SendRunReport()

	msgs := server.messages()
	if len(msgs) != 2 {
		t.Fatalf("got %d emails, want 2 (info and error recipients)", len(msgs))
	}
	if got := strings.Join(msgs[0].rcpts, ","); got != "customer@example.com" {
		t.Errorf("first email went to %s, want customer@example.com", got)
	}
	if got := strings.Join(msgs[1].rcpts, ","); got != "ops@example.com,oncall@example.com" {
		t.Errorf("second email went to %s, want ops@example.com,oncall@example.com", got)
	}

	msg, err := mail.ReadMessage(strings.NewReader(msgs[0].data))
	if err != nil {
		t.Fatal(err)
	}
	subject, _ := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	if !strings.HasPrefix(subject, "[HATALI] Veritabanı yedeği - db01 - ") {
		t.Errorf("subject = %q", subject)
	}
	html := sentPart(t, msgs[0].data, ofType("text/html"))
	for _, want := range []string{"Yedek hatalarla tamamlandı", "shop", "crm", "Tamamlandı", "exit status 2", "2,0 KB", "cid:" + iconFile, "Hatalar (1)"} {
		if !strings.Contains(html, want) {
			t.Errorf("HTML report misses %q", want)
		}
	}
	if strings.Contains(html, "cid:"+fullFile) {
		t.Error("HTML report refers to a logo that is not installed")
	}
	if got := sentPart(t, msgs[0].data, ofType("image/png")); got != "icon-bytes" {
		t.Errorf("embedded logo = %q, want the installed file", got)
	}
	attached := sentPart(t, msgs[0].data, isAttachment)
	if !strings.Contains(attached, "ERROR  Couldn't back up crm") || !strings.Contains(attached, "INFO  MySQL backup started") {
		t.Errorf("attached log = %q", attached)
	}
	plain := strings.ReplaceAll(sentPart(t, msgs[0].data, ofType("text/plain")), "\r\n", "\n")
	if !strings.Contains(plain, "- crm: Hata\n") || !strings.Contains(plain, "- shop: Tamamlandı, 2,0 KB\n") {
		t.Errorf("plain text report = %q", plain)
	}
}

func TestSendRunReportSkipsCleanRunWithOnlyOnError(t *testing.T) {
	old := config.Parameters.Notify.Email
	t.Cleanup(func() { config.Parameters.Notify.Email = old })
	server := startFakeSMTP(t)
	host, port, _ := net.SplitHostPort(server.addr)
	config.Parameters.Notify.Email.Enabled = true
	config.Parameters.Notify.Email.OnlyOnError = true
	config.Parameters.Notify.Email.Info = config.EmailConfig{SmtpHost: host, SmtpPort: port, From: "b@example.com", To: "c@example.com"}

	StartRun()
	RecordDB(DBResult{Name: "shop", Files: 1})
	SendRunReport()
	if n := len(server.messages()); n != 0 {
		t.Fatalf("sent %d emails for a clean run with onlyOnError", n)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// sentPart returns the decoded body of the first MIME part of raw that match accepts.
func sentPart(t *testing.T, raw string, match func(header map[string][]string) bool) string {
	t.Helper()
	msg, err := mail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if body, ok := findPart(msg.Header, msg.Body, match); ok {
		return body
	}
	t.Fatal("email has no such part")
	return ""
}

func headerValue(h map[string][]string, key string) string {
	if v := h[key]; len(v) > 0 {
		return v[0]
	}
	return ""
}

func isAttachment(h map[string][]string) bool {
	return strings.HasPrefix(headerValue(h, "Content-Disposition"), "attachment")
}

// ofType matches a part of the message's body, not an attachment, by its media type.
func ofType(mediaType string) func(map[string][]string) bool {
	return func(h map[string][]string) bool {
		got, _, _ := mime.ParseMediaType(headerValue(h, "Content-Type"))
		return got == mediaType && !isAttachment(h)
	}
}

func findPart(header map[string][]string, body io.Reader, match func(map[string][]string) bool) (string, bool) {
	mediaType, params, _ := mime.ParseMediaType(headerValue(header, "Content-Type"))
	if strings.HasPrefix(mediaType, "multipart/") {
		mr := multipart.NewReader(body, params["boundary"])
		for {
			p, err := mr.NextPart()
			if err != nil {
				return "", false
			}
			if s, ok := findPart(p.Header, p, match); ok {
				return s, true
			}
		}
	}
	if !match(header) {
		return "", false
	}
	var r io.Reader = body
	switch strings.ToLower(headerValue(header, "Content-Transfer-Encoding")) {
	case "base64":
		r = base64.NewDecoder(base64.StdEncoding, body)
	case "quoted-printable":
		r = quotedprintable.NewReader(body)
	}
	data, _ := io.ReadAll(r)
	return string(data), true
}

type fakeSMTP struct {
	addr string
	got  chan sentMail
}

type sentMail struct {
	rcpts []string
	data  string
}

// startFakeSMTP starts an SMTP server that accepts any mail, without TLS or login.
func startFakeSMTP(t *testing.T) *fakeSMTP {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	s := &fakeSMTP{addr: ln.Addr().String(), got: make(chan sentMail, 10)}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

func (s *fakeSMTP) serve(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	reply := func(line string) { _, _ = conn.Write([]byte(line + "\r\n")) }
	reply("220 fake")
	var rcpts []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			reply("250 fake")
		case strings.HasPrefix(cmd, "RCPT TO:"):
			rcpts = append(rcpts, strings.Trim(strings.TrimSpace(line)[len("RCPT TO:"):], "<>"))
			reply("250 ok")
		case cmd == "DATA":
			reply("354 go on")
			var data strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				data.WriteString(strings.TrimPrefix(l, "."))
			}
			s.got <- sentMail{rcpts: rcpts, data: data.String()}
			rcpts = nil
			reply("250 ok")
		case cmd == "QUIT":
			reply("221 bye")
			return
		default:
			reply("250 ok")
		}
	}
}

// messages returns the emails received so far, waiting briefly for any in flight.
func (s *fakeSMTP) messages() []sentMail {
	var got []sentMail
	for {
		select {
		case m := <-s.got:
			got = append(got, m)
		case <-time.After(200 * time.Millisecond):
			return got
		}
	}
}
