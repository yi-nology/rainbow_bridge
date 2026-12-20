package service

import (
	"context"
	"strings"
	"sync"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/oekit/pkg/errors"
	appconfig "github.com/yi-nology/rainbow_bridge/pkg/config"
)

type minioClientKey struct {
	endpoint  string
	accessKey string
	secretKey string
	useSSL    bool
	region    string
}

var (
	minioClientsMu sync.Mutex
	minioClients   = map[minioClientKey]*minio.Client{}
	minioEnsured   = map[minioClientKey]bool{}
)

func sharedMinioClient(cfg appconfig.MinioConfig) (*minio.Client, error) {
	key := minioClientKey{
		endpoint:  strings.TrimSpace(cfg.Endpoint),
		accessKey: cfg.AccessKey,
		secretKey: cfg.SecretKey,
		useSSL:    cfg.UseSSL,
		region:    cfg.Region,
	}
	minioClientsMu.Lock()
	defer minioClientsMu.Unlock()

	if cli, ok := minioClients[key]; ok {
		return cli, nil
	}
	cli, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure: cfg.UseSSL,
		Region: cfg.Region,
	})
	if err != nil {
		return nil, err
	}
	minioClients[key] = cli
	return cli, nil
}

// ensureMinioBucket verifies and creates the asset bucket once per config
// instead of issuing a BucketExists RPC on every request.
func ensureMinioBucket(ctx context.Context, cli *minio.Client, cfg appconfig.MinioConfig) error {
	key := minioClientKey{
		endpoint:  strings.TrimSpace(cfg.Endpoint),
		accessKey: cfg.AccessKey,
		secretKey: cfg.SecretKey,
		useSSL:    cfg.UseSSL,
		region:    cfg.Region,
	}
	minioClientsMu.Lock()
	if minioEnsured[key] {
		minioClientsMu.Unlock()
		return nil
	}
	minioClientsMu.Unlock()

	exists, err := cli.BucketExists(ctx, cfg.Bucket)
	if err != nil {
		return err
	}
	if !exists {
		if err := cli.MakeBucket(ctx, cfg.Bucket, minio.MakeBucketOptions{Region: cfg.Region}); err != nil {
			return err
		}
	}

	minioClientsMu.Lock()
	minioEnsured[key] = true
	minioClientsMu.Unlock()
	return nil
}

func (s *Service) releaseMinioClient() (*minio.Client, error) {
	if s.config == nil || s.config.Storage.Type != "minio" {
		return nil, errors.New("MinIO source is not configured")
	}
	return sharedMinioClient(s.config.Storage.Minio)
}

func (s *Service) snapshotMinioClient() (*minio.Client, error) {
	if s.config == nil {
		return nil, releaseStorageError(errors.New("snapshot connection is not configured"))
	}
	cli, err := sharedMinioClient(s.config.Storage.Minio)
	if err != nil {
		return nil, releaseStorageError(errors.Wrap(err, "invalid snapshot connection"))
	}
	return cli, nil
}
