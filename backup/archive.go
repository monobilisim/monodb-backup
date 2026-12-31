package backup

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// archivedFile is a file in the backup storage. Its key is relative to the target's path.
type archivedFile struct {
	key      string
	modified time.Time
}

type archivedLog struct {
	archivedFile
	name    string
	created time.Time
}

func usesS3() bool { return params.BackupType.Type == "s3" || params.BackupType.Type == "minio" }

func keyPrefix(target uploaderStruct) string {
	if target.instance.Path == "" {
		return ""
	}
	return target.instance.Path + "/"
}

// listArchive lists the backup storage: the first S3 target that answers, or the local folder.
func listArchive(ctx context.Context, prefix string) ([]archivedFile, error) {
	if usesS3() {
		var errs []error
		for _, target := range uploaders {
			files, err := listS3(ctx, target, prefix)
			if err == nil {
				return files, nil
			}
			errs = append(errs, fmt.Errorf("%s: %w", s3TargetName(target.instance), err))
		}
		return nil, errors.Join(errs...)
	}
	var files []archivedFile
	root := filepath.Join(params.BackupDestination, prefix)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		key, err := filepath.Rel(params.BackupDestination, path)
		files = append(files, archivedFile{filepath.ToSlash(key), info.ModTime()})
		return err
	})
	return files, err
}

func listS3(ctx context.Context, target uploaderStruct, prefix string) ([]archivedFile, error) {
	var files []archivedFile
	pages := s3.NewListObjectsV2Paginator(target.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(target.instance.Bucket),
		Prefix: aws.String(keyPrefix(target) + prefix),
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, obj := range page.Contents {
			files = append(files, archivedFile{strings.TrimPrefix(aws.ToString(obj.Key), keyPrefix(target)), aws.ToTime(obj.LastModified)})
		}
	}
	return files, nil
}

func openArchived(ctx context.Context, key string) (io.ReadCloser, error) {
	if !usesS3() {
		return os.Open(filepath.Join(params.BackupDestination, key))
	}
	var errs []error
	for _, target := range uploaders {
		obj, err := target.client.GetObject(ctx, &s3.GetObjectInput{
			Bucket: aws.String(target.instance.Bucket),
			Key:    aws.String(keyPrefix(target) + key),
		})
		if err == nil {
			return obj.Body, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", s3TargetName(target.instance), err))
	}
	return nil, errors.Join(errs...)
}

// unpack writes the uncompressed content of an archived file to w.
func (r *recovery) unpack(key string, w io.Writer) error {
	in, err := openArchived(r.ctx, key)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	if !strings.HasSuffix(key, ".7z") {
		zr, err := gzip.NewReader(in)
		if err != nil {
			return err
		}
		_, err = io.Copy(w, zr)
		return err
	}
	// 7z can't read an archive from a pipe.
	f, err := os.CreateTemp(r.dir, "*.7z")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := io.Copy(f, in); err != nil {
		return errors.Join(err, f.Close())
	}
	if err := f.Close(); err != nil {
		return err
	}
	cmd := r.background("7z", "e", "-so", "-p"+params.ArchivePass, f.Name())
	cmd.Stdout = w
	return run(cmd)
}

// fetchLog returns the path of the unpacked binary log, fetching it when it isn't there yet.
func (r *recovery) fetchLog(log archivedLog) (string, error) {
	path := filepath.Join(r.dir, strings.TrimSuffix(filepath.Base(log.key), filepath.Ext(log.key)))
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	if err := errors.Join(r.unpack(log.key, f), f.Close()); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("%s: %w", log.key, err)
	}
	return path, nil
}

var archivedLogName = regexp.MustCompile(`^Binlog/([^/]+)/(.+\.\d+)-(\d{8}T\d{6}Z)\.(gz|7z)$`)

// archivedLogs picks the binary logs of a server, in the order they were written.
func archivedLogs(files []archivedFile, server string) []archivedLog {
	var logs []archivedLog
	for _, f := range files {
		m := archivedLogName.FindStringSubmatch(f.key)
		if m == nil || m[1] != server {
			continue
		}
		created, err := time.Parse("20060102T150405Z", m[3])
		if err != nil {
			continue
		}
		logs = append(logs, archivedLog{f, m[2], created})
	}
	sort.Slice(logs, func(i, j int) bool {
		if !logs[i].created.Equal(logs[j].created) {
			return logs[i].created.Before(logs[j].created)
		}
		return logs[i].name < logs[j].name
	})
	return logs
}

// expireBinlogs deletes a server's archived binary logs that are older than mysql.binlogKeepDays.
func expireBinlogs(host string) error {
	if params.MySQL.BinlogKeepDays <= 0 {
		return nil
	}
	limit := time.Now().AddDate(0, 0, -params.MySQL.BinlogKeepDays)
	prefix := "Binlog/" + host + "/"
	var errs []error
	for _, target := range uploaders {
		files, err := listS3(context.Background(), target, prefix)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		old := expired(files, limit)
		for len(old) > 0 {
			n := min(len(old), 1000)
			var ids []types.ObjectIdentifier
			for _, f := range old[:n] {
				ids = append(ids, types.ObjectIdentifier{Key: aws.String(keyPrefix(target) + f.key)})
			}
			out, err := target.client.DeleteObjects(context.Background(), &s3.DeleteObjectsInput{
				Bucket: aws.String(target.instance.Bucket), Delete: &types.Delete{Objects: ids}})
			if err != nil {
				errs = append(errs, err)
				break
			}
			for _, e := range out.Errors {
				errs = append(errs, errors.New(aws.ToString(e.Key)+": "+aws.ToString(e.Message)))
			}
			logger.Info("Deleted " + strconv.Itoa(n-len(out.Errors)) + " old binary log(s) from " + s3TargetName(target.instance))
			old = old[n:]
		}
	}
	dir := filepath.Join(params.BackupDestination, prefix)
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		errs = append(errs, err)
	}
	var local []archivedFile
	for _, e := range entries {
		if info, err := e.Info(); err == nil {
			local = append(local, archivedFile{prefix + e.Name(), info.ModTime()})
		}
	}
	for _, f := range expired(local, limit) {
		errs = append(errs, os.Remove(filepath.Join(params.BackupDestination, f.key)))
	}
	return errors.Join(errs...)
}

func expired(files []archivedFile, limit time.Time) []archivedFile {
	var old []archivedFile
	for _, f := range files {
		if archivedLogName.MatchString(f.key) && f.modified.Before(limit) {
			old = append(old, f)
		}
	}
	return old
}
