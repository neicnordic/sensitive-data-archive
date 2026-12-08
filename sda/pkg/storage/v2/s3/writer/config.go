package writer

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/c2h5oh/datasize"
	"github.com/go-viper/mapstructure/v2"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/observability"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/storage/v2/locationbroker"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/storage/v2/storageerrors"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/viper"
	"go.opentelemetry.io/contrib/instrumentation/github.com/aws/aws-sdk-go-v2/otelaws" // nolint: staticcheck
	"go.opentelemetry.io/otel/attribute"
)

type endpointConfig struct {
	AccessKey      string `mapstructure:"access_key"` // #nosec G117 -- needs to be exported for unmarshalling
	BucketPrefix   string `mapstructure:"bucket_prefix"`
	CACert         string `mapstructure:"ca_cert"`
	ChunkSize      string `mapstructure:"chunk_size"`
	chunkSizeBytes uint64
	MaxBuckets     uint64 `mapstructure:"max_buckets"`
	MaxObjects     uint64 `mapstructure:"max_objects"`
	MaxSize        string `mapstructure:"max_size"`
	maxSizeBytes   uint64
	Region         string `mapstructure:"region"`
	SecretKey      string `mapstructure:"secret_key"`
	Endpoint       string `mapstructure:"endpoint"`
	DisableHTTPS   bool   `mapstructure:"disable_https"`
	WriterDisabled bool   `mapstructure:"writer_disabled"`

	s3Client *s3.Client // cached s3 client for this endpoint, created by getS3Client
}

func loadConfig(backendName string) ([]*endpointConfig, error) {
	var endpointConf []*endpointConfig

	err := viper.UnmarshalKey(
		"storage."+backendName+".s3",
		&endpointConf,
		func(config *mapstructure.DecoderConfig) {
			config.WeaklyTypedInput = true
			config.ZeroFields = true
		},
	)
	if err != nil {
		return nil, err
	}

	var writerEndpoints []*endpointConfig

	for _, e := range endpointConf {
		// A writer_disabled entry is the config for a reader. Writing to it is
		// not supported, and deleting counts as a write, so it is dropped here
		// and the writer never sees it.
		if e.WriterDisabled {
			continue
		}
		switch {
		case e.Endpoint == "":
			return nil, errors.New("missing required parameter: endpoint")
		case e.AccessKey == "":
			return nil, errors.New("missing required parameter: access_key")
		case e.SecretKey == "":
			return nil, errors.New("missing required parameter: secret_key")
		case e.BucketPrefix == "":
			return nil, errors.New("missing required parameter: bucket_prefix")
		default:
			switch {
			case strings.HasPrefix(e.Endpoint, "http:") && !e.DisableHTTPS:
				return nil, errors.New("http scheme in endpoint when using HTTPS")
			case strings.HasPrefix(e.Endpoint, "https:") && e.DisableHTTPS:
				return nil, errors.New("https scheme in endpoint when HTTPS is disabled")
			default:
			}

			if !strings.HasPrefix(e.Endpoint, "https:") && !strings.HasPrefix(e.Endpoint, "http:") {
				return nil, errors.New("unsupported or no scheme in endpoint")
			}

			if e.ChunkSize != "" {
				byteSize, err := datasize.ParseString(e.ChunkSize)
				if err != nil {
					return nil, errors.New("could not parse chunk_size as a valid data size")
				}
				if byteSize < 5*datasize.MB {
					return nil, errors.New("chunk_size can not be smaller than 5mb")
				}
				if byteSize > 1*datasize.GB {
					return nil, errors.New("chunk_size can not be bigger than 1gb")
				}
				e.chunkSizeBytes = byteSize.Bytes()
			}
			if e.MaxSize != "" {
				byteSize, err := datasize.ParseString(e.MaxSize)
				if err != nil {
					return nil, errors.New("could not parse max_size as a valid data size")
				}
				e.maxSizeBytes = byteSize.Bytes()
			}
			if e.MaxBuckets == 0 {
				e.MaxBuckets = 1
			}
			if e.Region == "" {
				e.Region = "us-east-1"
			}
		}

		writerEndpoints = append(writerEndpoints, e)
	}

	return writerEndpoints, nil
}

func (endpointConf *endpointConfig) getS3Client(ctx context.Context) (*s3.Client, error) {
	if endpointConf.s3Client != nil {
		return endpointConf.s3Client, nil
	}

	transport, err := endpointConf.transportConfigS3()
	if err != nil {
		return nil, fmt.Errorf("failed to config s3 transport, due to: %v", err)
	}

	s3cfg, err := config.LoadDefaultConfig(
		ctx,
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(endpointConf.AccessKey, endpointConf.SecretKey, "")),
		config.WithHTTPClient(&http.Client{Transport: transport}),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to load default S3 config, due to: %v", err)
	}
	endpoint := endpointConf.Endpoint
	switch {
	case !strings.HasPrefix(endpoint, "http") && endpointConf.DisableHTTPS:
		endpoint = "http://" + endpoint
	case !strings.HasPrefix(endpoint, "https") && !endpointConf.DisableHTTPS:
		endpoint = "https://" + endpoint
	default:
	}

	endpointConf.s3Client = s3.NewFromConfig(
		s3cfg,
		func(o *s3.Options) {
			o.BaseEndpoint = aws.String(endpoint)
			o.EndpointOptions.DisableHTTPS = endpointConf.DisableHTTPS
			o.Region = endpointConf.Region
			o.UsePathStyle = true
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
			otelaws.AppendMiddlewares(&o.APIOptions)
		},
	)

	return endpointConf.s3Client, nil
}

// transportConfigS3 is a helper method to setup TLS for the S3 client.
func (endpointConf *endpointConfig) transportConfigS3() (http.RoundTripper, error) {
	cfg := new(tls.Config)

	// Read system CAs
	systemCAs, err := x509.SystemCertPool()
	if err != nil {
		log.Errorf("failed to read system CAs: %v, using an empty pool as base", err)
		systemCAs = x509.NewCertPool()
	}
	cfg.RootCAs = systemCAs

	if endpointConf.CACert != "" {
		caCert, err := os.ReadFile(endpointConf.CACert)
		if err != nil {
			return nil, fmt.Errorf("failed to append %q to RootCAs, due to: %v", caCert, err)
		}
		if ok := cfg.RootCAs.AppendCertsFromPEM(caCert); !ok {
			log.Debug("no certs appended, using system certs only")
		}
	}

	return &http.Transport{
		TLSClientConfig:   cfg,
		ForceAttemptHTTP2: true,
	}, nil
}

func (endpointConf *endpointConfig) findActiveBucket(ctx context.Context, backendName string, locationBroker locationbroker.LocationBroker) (string, error) {
	ctx, span := observability.StartSpan(ctx, "storage.s3.writer.findActiveBucket",
		attribute.String("backend", backendName),
		attribute.String("endpoint", endpointConf.Endpoint),
	)
	defer span.End()

	client, err := endpointConf.getS3Client(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to create S3 client to endpoint: %s, due to %v", endpointConf.Endpoint, err)
	}

	bucketsRsp, err := client.ListBuckets(ctx, &s3.ListBucketsInput{})
	if err != nil {
		return "", fmt.Errorf("failed to call S3 client at endpoint: %s, due to %v", endpointConf.Endpoint, err)
	}

	var bucketsWithPrefix []string
	for _, bucket := range bucketsRsp.Buckets {
		if strings.HasPrefix(aws.ToString(bucket.Name), endpointConf.BucketPrefix) {
			bucketsWithPrefix = append(bucketsWithPrefix, aws.ToString(bucket.Name))
		}
	}

	if len(bucketsWithPrefix) == 0 {
		activeBucket := endpointConf.BucketPrefix + "1"
		_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &activeBucket})
		if err != nil {
			return "", fmt.Errorf("failed to create S3 bucket: %s at endpoint: %s, due to %v", activeBucket, endpointConf.Endpoint, err)
		}

		return activeBucket, nil
	}

	sortBucketsNumerically(bucketsWithPrefix, endpointConf.BucketPrefix)

	// Without limits every bucket has room, so skip the location broker, whose database lookup can be slow
	if endpointConf.MaxObjects == 0 && endpointConf.maxSizeBytes == 0 {
		return bucketsWithPrefix[0], nil
	}

	// find first bucket with available object count and size
	for _, bucket := range bucketsWithPrefix {
		loc := endpointConf.Endpoint + "/" + bucket
		if endpointConf.MaxObjects > 0 {
			count, err := locationBroker.GetObjectCount(ctx, backendName, loc)
			if err != nil {
				return "", fmt.Errorf("failed to get object count of location %s, due to %v", loc, err)
			}
			if count >= endpointConf.MaxObjects {
				continue
			}
		}

		if endpointConf.maxSizeBytes > 0 {
			size, err := locationBroker.GetSize(ctx, backendName, loc)
			if err != nil {
				return "", fmt.Errorf("failed to get size of location %s, due to %v", loc, err)
			}
			if size >= endpointConf.maxSizeBytes {
				continue
			}
		}

		return bucket, nil
	}

	// All created buckets are full, check if we should create new one after latest increment
	if uint64(len(bucketsWithPrefix)) >= endpointConf.MaxBuckets && endpointConf.MaxBuckets > 0 {
		return "", storageerrors.ErrorNoFreeBucket
	}

	currentInc, err := strconv.Atoi(strings.TrimPrefix(bucketsWithPrefix[len(bucketsWithPrefix)-1], endpointConf.BucketPrefix))
	if err != nil {
		return "", fmt.Errorf("failed to generate next bucket increment after bucket %s, due to %v", bucketsWithPrefix[len(bucketsWithPrefix)-1], err)
	}
	activeBucket := fmt.Sprintf("%s%d", endpointConf.BucketPrefix, currentInc+1)
	_, err = client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &activeBucket})
	if err != nil {
		return "", fmt.Errorf("failed to create S3 bucket: %s at endpoint: %s, due to %v", activeBucket, endpointConf.Endpoint, err)
	}

	return activeBucket, nil
}

// sortBucketsNumerically sorts buckets in place by the integer suffix that
// follows prefix so `<prefix>10` comes after `<prefix>9`, not after
// `<prefix>1`. With plain lexical ordering the 11th bucket lookup picked
// `<prefix>9` as the "latest" entry and tried to recreate `<prefix>2`,
// which the S3 API then rejected with BucketAlreadyExists (#2413). If a
// bucket name can't be parsed as `<prefix><number>` we fall back to
// lexical ordering between that pair so the function stays total.
func sortBucketsNumerically(buckets []string, prefix string) {
	slices.SortFunc(buckets, func(a, b string) int {
		aInc, aErr := strconv.Atoi(strings.TrimPrefix(a, prefix))
		bInc, bErr := strconv.Atoi(strings.TrimPrefix(b, prefix))
		if aErr != nil || bErr != nil {
			return strings.Compare(a, b)
		}

		return aInc - bInc
	})
}
