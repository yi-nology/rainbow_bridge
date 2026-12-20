package service

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/oekit/concurrency/breaker"
	"github.com/oekit/pkg/errors"
	"github.com/yi-nology/rainbow_bridge/biz/observability"
	appconfig "github.com/yi-nology/rainbow_bridge/pkg/config"
)

const (
	minioBreakerConsecutiveFailures = 5
	minioBreakerCooldown            = 20 * time.Second
	minioBreakerProbeTimeout        = 10 * time.Second
)

var (
	minioBreakerOnce sync.Once
	minioBreaker     breaker.Breaker
)

func newMinioBreaker(opts ...breaker.BreakerOption) breaker.Breaker {
	base := []breaker.BreakerOption{
		breaker.WithConsecutiveFailures(minioBreakerConsecutiveFailures),
		breaker.WithCooldown(minioBreakerCooldown),
		breaker.WithProbeTimeout(minioBreakerProbeTimeout),
	}
	base = append(base, opts...)
	return breaker.NewBreaker("minio-storage", base...)
}

func getMinioBreaker() breaker.Breaker {
	minioBreakerOnce.Do(func() {
		minioBreaker = newMinioBreaker()
	})
	return minioBreaker
}

// MinioBreakerState returns the current circuit breaker state for MinIO storage calls.
func MinioBreakerState() string {
	return getMinioBreaker().State().String()
}

// guardMinioCall executes an outbound MinIO network operation under the MinIO
// three-state circuit breaker so MinIO outages fail fast instead of stalling HTTP handlers.
func guardMinioCall(ctx context.Context, fn func() error) error {
	return guardMinioCallWithBreaker(ctx, getMinioBreaker(), fn)
}

func guardMinioCallWithBreaker(ctx context.Context, b breaker.Breaker, fn func() error) error {
	err := b.Do(ctx, fn)
	if errors.Is(err, breaker.ErrCircuitOpen) {
		observability.Default().MinioBreakerRejects.Inc()
	}
	return err
}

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

	var exists bool
	err := guardMinioCall(ctx, func() error {
		var bErr error
		exists, bErr = cli.BucketExists(ctx, cfg.Bucket)
		return bErr
	})
	if err != nil {
		return err
	}
	if !exists {
		if err := guardMinioCall(ctx, func() error {
			return cli.MakeBucket(ctx, cfg.Bucket, minio.MakeBucketOptions{Region: cfg.Region})
		}); err != nil {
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
