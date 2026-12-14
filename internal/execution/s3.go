package execution

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// maxObject bounds any one object read back, so a hostile or broken worker cannot exhaust the
// coordinator's memory with one output; a read that knows what it reads is bounded tighter.
const maxObject = 512 << 20

// readBounded reads body, refusing it with errTooLarge past limit, and limit past maxObject.
func readBounded(key string, body io.Reader, limit int64) ([]byte, error) {
	limit = min(limit, maxObject)
	out, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(out)) > limit {
		return nil, fmt.Errorf("reading %s: %w: %d bytes", key, errTooLarge, limit)
	}
	return out, nil
}

// An analysis is a minute or more of a worker's CPU and a store restarting beside it is gone for
// seconds, so a read or write waits out a minute of the store's absence before it fails the attempt;
// one coordinator reads for every attempt in flight, so no retry quota cuts that short.
const storeAttempts = 10

var storeBackoff retry.BackoffDelayer = retry.NewExponentialJitterBackoff(10 * time.Second)

// S3Store is an object store in one bucket under one prefix: S3 on EKS, MinIO beside kind.
type S3Store struct {
	client *s3.Client
	bucket string
	prefix string
}

// S3Env is every variable S3FromEnv reads, which a worker needs as its coordinator has them.
var S3Env = []string{"ABOM_S3_ENDPOINT", "ABOM_S3_REGION", "ABOM_S3_BUCKET", "ABOM_S3_PREFIX", "ABOM_S3_PATH_STYLE"}

// hostLabel is a bucket name, or a part of one, as the SDK puts it in a host: 3 to 63 lowercase letters,
// digits and hyphens.
var hostLabel = regexp.MustCompile(`^[a-z0-9-]{3,63}$`)

// virtualHostable is the SDK's rule for a bucket that can be a host's name: each of its labels, which are
// its dotted parts where subdomains are allowed and all of it where not, is a host label, and the whole
// is not an IP address.
func virtualHostable(bucket string, subdomains bool) bool {
	if net.ParseIP(bucket) != nil {
		return false
	}
	labels := []string{bucket}
	if subdomains {
		labels = strings.Split(bucket, ".")
	}
	return !slices.ContainsFunc(labels, func(l string) bool { return !hostLabel.MatchString(l) })
}

// S3VirtualHost is the host the SDK addresses bucket at on a store of its own, which is the bucket's name
// ahead of the endpoint's host, and that endpoint host. Both are empty where it addresses the endpoint
// itself: with path-style addressing, at an address, or for a bucket whose name cannot be a host. Over
// http the SDK lets a dotted name be one; over https it does not.
func S3VirtualHost(endpoint, bucket string, pathStyle bool) (virtual, host string) {
	if endpoint == "" || pathStyle {
		return "", ""
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || !virtualHostable(bucket, u.Scheme == "http") {
		return "", ""
	}
	if _, err := netip.ParseAddr(u.Hostname()); err == nil {
		return "", ""
	}
	return bucket + "." + u.Hostname(), u.Hostname()
}

// S3FromEnv configures the store from S3Env, which a variable it does not name is never read through,
// and the SDK's own credential chain, which reads AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, or Pod
// Identity on EKS.
func S3FromEnv(ctx context.Context) (*S3Store, error) {
	env := map[string]string{}
	for _, name := range S3Env {
		env[name] = os.Getenv(name)
	}
	bucket := env["ABOM_S3_BUCKET"]
	if bucket == "" {
		return nil, fmt.Errorf("ABOM_S3_BUCKET names no bucket for attempt artifacts")
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cmp.Or(env["ABOM_S3_REGION"], "us-east-1")))
	if err != nil {
		return nil, fmt.Errorf("configuring S3: %w", err)
	}
	endpoint := env["ABOM_S3_ENDPOINT"]
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
		o.UsePathStyle = env["ABOM_S3_PATH_STYLE"] == "true"
		o.Retryer = retry.NewStandard(func(r *retry.StandardOptions) {
			r.MaxAttempts, r.Backoff, r.RateLimiter = storeAttempts, storeBackoff, ratelimit.None
		})
	})
	prefix := strings.TrimSuffix(env["ABOM_S3_PREFIX"], "/")
	if prefix != "" {
		prefix += "/"
	}
	return &S3Store{client: client, bucket: bucket, prefix: prefix}, nil
}

func (s *S3Store) Put(ctx context.Context, key string, body []byte) error {
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(s.prefix + key),
		Body: bytes.NewReader(body), ContentLength: aws.Int64(int64(len(body)))})
	if err != nil {
		return fmt.Errorf("writing %s: %w", key, err)
	}
	return nil
}

// Delete removes keys in requests of up to a thousand, S3's most.
func (s *S3Store) Delete(ctx context.Context, keys []string) error {
	for batch := range slices.Chunk(keys, 1000) {
		objects := make([]types.ObjectIdentifier, 0, len(batch))
		for _, key := range batch {
			objects = append(objects, types.ObjectIdentifier{Key: aws.String(s.prefix + key)})
		}
		out, err := s.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String(s.bucket),
			Delete: &types.Delete{Objects: objects, Quiet: aws.Bool(true)}})
		if err != nil {
			return fmt.Errorf("deleting %d objects: %w", len(batch), err)
		}
		if len(out.Errors) > 0 {
			return fmt.Errorf("deleting %s: %s", aws.ToString(out.Errors[0].Key), aws.ToString(out.Errors[0].Message))
		}
	}
	return nil
}

func (s *S3Store) Get(ctx context.Context, key string, limit int64) ([]byte, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(s.prefix + key)})
	var missing *types.NoSuchKey
	if errors.As(err, &missing) {
		return nil, fmt.Errorf("reading %s: %w", key, errNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", key, err)
	}
	defer out.Body.Close()
	if n := out.ContentLength; n != nil && *n > min(limit, maxObject) {
		return nil, fmt.Errorf("reading %s: %w: %d bytes", key, errTooLarge, min(limit, maxObject))
	}
	return readBounded(key, out.Body, limit)
}
