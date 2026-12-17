package backup

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"monodb-backup/config"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

type uploaderStruct struct {
	instance config.BackupTypeInfo
	client   *s3.Client
	uploader *manager.Uploader
}

var uploaders []uploaderStruct

func mustGetSystemCertPool() *x509.CertPool {
	pool, err := x509.SystemCertPool()
	if err != nil {
		return x509.NewCertPool()
	}
	return pool
}

func InitializeS3Session() {
	ctx := context.Background()
	uploaders = nil // with runEveryCron this runs before each backup

	for _, s3Instance := range params.BackupType.Info {
		configOptions := []func(*awsconfig.LoadOptions) error{
			awsconfig.WithRegion(s3Instance.Region),
			awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
				s3Instance.AccessKey,
				s3Instance.SecretKey,
				"",
			)),
		}

		if s3Instance.Endpoint != "" {
			tr := &http.Transport{
				Proxy: http.ProxyFromEnvironment,
				DialContext: (&net.Dialer{
					Timeout:   30 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				MaxIdleConns:          256,
				MaxIdleConnsPerHost:   16,
				ResponseHeaderTimeout: time.Minute,
				IdleConnTimeout:       time.Minute,
				TLSHandshakeTimeout:   10 * time.Second,
				ExpectContinueTimeout: 10 * time.Second,
				DisableCompression:    true,
			}

			if s3Instance.Secure {
				tr.TLSClientConfig = &tls.Config{
					MinVersion: tls.VersionTLS12,
				}
				if f := os.Getenv("SSL_CERT_FILE"); f != "" {
					rootCAs := mustGetSystemCertPool()
					data, err := os.ReadFile(f)
					if err == nil {
						rootCAs.AppendCertsFromPEM(data)
					}
					tr.TLSClientConfig.RootCAs = rootCAs
				}
			}
			if s3Instance.InsecureSkipVerify {
				if tr.TLSClientConfig == nil {
					tr.TLSClientConfig = &tls.Config{}
				}
				tr.TLSClientConfig.InsecureSkipVerify = true
			}

			httpClient := &http.Client{Transport: tr}
			configOptions = append(configOptions, awsconfig.WithHTTPClient(httpClient))
		}

		cfg, err := awsconfig.LoadDefaultConfig(ctx, configOptions...)
		if err != nil {
			logger.Fatal("Couldn't initialize S3 config: " + err.Error())
			return
		}

		client := s3.NewFromConfig(cfg, func(o *s3.Options) {
			o.UsePathStyle = true
			if s3Instance.Endpoint != "" {
				o.BaseEndpoint = aws.String(s3Instance.Endpoint)
			}
		})

		uploader := manager.NewUploader(client, func(u *manager.Uploader) {
			u.PartSize = config.Parameters.PartSize * 1024 * 1024
			u.Concurrency = 10
		})

		uploaders = append(uploaders, uploaderStruct{
			instance: s3Instance,
			client:   client,
			uploader: uploader,
		})
	}
}

func uploadFileToS3(ctx context.Context, src, dst, db string, reader io.Reader, s3Instance *uploaderStruct) error {
	bucketName := s3Instance.instance.Bucket

	if reader == nil {
		src = strings.TrimSuffix(src, "/")
		file, err := os.Open(src)
		if err != nil {
			logger.Error("Couldn't open file " + src + " to read - Error: " + err.Error())
			return err
		}
		defer func() { _ = file.Close() }()
		logger.Info("Successfully opened file " + src + " to read.")
		reader = file
	} else {
		src = db
	}

	if err := cleanupS3(ctx, s3Instance); err != nil {
		return err
	}

	_, err := s3Instance.uploader.Upload(ctx, &s3.PutObjectInput{
		Bucket: aws.String(bucketName),
		Key:    aws.String(dst),
		Body:   reader,
	})
	if err != nil {
		logger.Error("Couldn't upload " + src + " to S3\nBucket: " + bucketName + " path: " + dst + "\n Error: " + err.Error())
		return err
	}

	logger.Info("Successfully uploaded " + src + " to S3\nBucket: " + bucketName + " path: " + dst)

	if params.Rotation.Enabled {
		if db == "mysql" {
			db = db + "_users"
		}

		targetID := s3Instance.instance.Bucket + "-" + s3Instance.instance.Endpoint + "-" + s3Instance.instance.AccessKey

		shouldRotate, name := rotate(db, targetID)

		if s3Instance.instance.Path != "" {
			name = s3Instance.instance.Path + "/" + name
		}
		extension := strings.Split(dst, ".")
		for i := 1; i < len(extension); i++ {
			name = name + "." + extension[i]
		}

		if shouldRotate {
			sourceObj, err := s3Instance.client.GetObject(ctx, &s3.GetObjectInput{
				Bucket: aws.String(bucketName),
				Key:    aws.String(dst),
			})
			if err != nil {
				logger.Error("Couldn't get source object for rotation\nBucket: " + bucketName + " path: " + dst + "\n Error: " + err.Error())
				return err
			}
			defer func() { _ = sourceObj.Body.Close() }()

			_, err = s3Instance.uploader.Upload(ctx, &s3.PutObjectInput{
				Bucket: aws.String(bucketName),
				Key:    aws.String(name),
				Body:   sourceObj.Body,
			})
			if err != nil {
				logger.Error("Couldn't create copy of " + src + " for rotation\nBucket: " + bucketName + " path: " + name + "\n Error: " + err.Error())
				return err
			}
			updateRotatedTimestamp(db, targetID)
			logger.Info("Successfully uploaded " + src + " to S3\nBucket: " + bucketName + " path: " + name)
		}
	}

	return nil
}

func cleanupS3(ctx context.Context, s3Instance *uploaderStruct) error {
	bucketName := s3Instance.instance.Bucket

	cleanupPrefix := func(prefix string, keep int, period string) error {
		if keep == 0 {
			return nil
		}

		realPrefix := prefix
		if s3Instance.instance.Path != "" {
			realPrefix = s3Instance.instance.Path + "/" + prefix
		}

		var backups []BackupFile
		paginator := s3.NewListObjectsV2Paginator(s3Instance.client, &s3.ListObjectsV2Input{
			Bucket: aws.String(bucketName),
			Prefix: aws.String(realPrefix),
		})

		for paginator.HasMorePages() {
			page, err := paginator.NextPage(ctx)
			if err != nil {
				return err
			}
			for _, obj := range page.Contents {
				if obj.LastModified != nil {
					backups = append(backups, BackupFile{
						Name: *obj.Key,
						Time: *obj.LastModified,
						Path: *obj.Key,
					})
				}
			}
		}

		var toDelete []BackupFile
		re := regexp.MustCompile(`(.+)-(week_\d+|Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec|Mon|Tue|Wed|Thu|Fri|Sat|Sun)`)

		grouped := make(map[string][]BackupFile)
		for _, f := range backups {
			parts := strings.Split(f.Name, "/")
			filename := parts[len(parts)-1]
			dbName := ""
			matches := re.FindStringSubmatch(filename)
			if len(matches) > 1 {
				dbName = matches[1]
			} else {
				dbName = filename
			}
			grouped[dbName] = append(grouped[dbName], f)
		}

		for _, group := range grouped {
			toDelete = append(toDelete, getFilesToDelete(group, period, keep)...)
		}

		if len(toDelete) > 0 {
			var objects []types.ObjectIdentifier
			for _, f := range toDelete {
				objects = append(objects, types.ObjectIdentifier{Key: aws.String(f.Path)})
			}

			for i := 0; i < len(objects); i += 1000 {
				end := i + 1000
				if end > len(objects) {
					end = len(objects)
				}

				_, err := s3Instance.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
					Bucket: aws.String(bucketName),
					Delete: &types.Delete{
						Objects: objects[i:end],
					},
				})
				if err != nil {
					return err
				}
				logger.Info("Deleted " + strconv.Itoa(len(objects[i:end])) + " old backups from S3 prefix: " + realPrefix)
			}
		}
		return nil
	}

	if params.Rotation.Keep.Daily > 0 {
		if err := cleanupPrefix("Daily/", params.Rotation.Keep.Daily, "daily"); err != nil {
			return err
		}
	}
	if params.Rotation.Keep.Weekly > 0 {
		if err := cleanupPrefix("Weekly/", params.Rotation.Keep.Weekly, "weekly"); err != nil {
			return err
		}
	}
	if params.Rotation.Keep.Monthly > 0 {
		if err := cleanupPrefix("Monthly/", params.Rotation.Keep.Monthly, "monthly"); err != nil {
			return err
		}
	}

	return nil

}

// uploadToS3 uploads the file at src as dst to every S3 target. It returns one result
// per target, in the order of uploaders.
func uploadToS3(src, dst, db string) []error {
	ctx := context.Background()
	errs := make([]error, len(uploaders))
	for i, s3Instance := range uploaders {
		finalDst := nameWithPath(dst)
		if s3Instance.instance.Path != "" {
			finalDst = s3Instance.instance.Path + "/" + finalDst
		}
		errs[i] = uploadFileToS3(ctx, src, finalDst, db, nil, &s3Instance)
	}
	return errs
}

// s3TargetName names an S3 target in reports: endpoint, bucket and path.
func s3TargetName(target config.BackupTypeInfo) string {
	name := strings.TrimSuffix(target.Endpoint, "/") + "/" + target.Bucket
	if target.Path != "" {
		name += "/" + strings.Trim(target.Path, "/")
	}
	return name
}
