// Package s3store provides a storage backend using AWS S3 or compatible servers.
//
// # Configuration
//
// In order to allow this backend to function properly, the user accessing the
// bucket must have at least following AWS IAM policy permissions for the
// bucket and all of its subresources:
//
//	s3:AbortMultipartUpload
//	s3:DeleteObject
//	s3:GetObject
//	s3:ListMultipartUploadParts
//	s3:PutObject
//
// While this package uses the official AWS SDK for Go, S3Store is able
// to work with any S3-compatible service such as MinIO. In order to change
// the HTTP endpoint used for sending requests to, adjust the `BaseEndpoint`
// option in the AWS SDK For Go V2 (https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/service/s3#Options).
//
// S3Store requires strong read-after-write consistency from the backing store;
// for multi-instance deployments a distributed Locker must serialize requests
// per upload (the storage layer performs no conditional writes of its own).
//
// # Implementation
//
// Once a new tus upload is initiated, multiple objects in S3 are created:
//
// First of all, a new info object is stored which contains a JSON-encoded blob
// of general information about the upload including its size and meta data.
// This kind of objects have the suffix ".info" in their key.
//
// In addition a new multipart upload
// (http://docs.aws.amazon.com/AmazonS3/latest/dev/uploadobjusingmpu.html) is
// created. Whenever a new chunk is uploaded to tusd using a PATCH request, a
// new part is pushed to the multipart upload on S3.
//
// If meta data is associated with the upload during creation, it will be added
// to the multipart upload and after finishing it, the meta data will be passed
// to the final object. However, the metadata which will be attached to the
// final object can only contain ASCII characters and every non-ASCII character
// will be replaced by a question mark (for example, "Menü" will be "Men?").
// However, this does not apply for the metadata returned by the GetInfo
// function since it relies on the info object for reading the metadata.
// Therefore, HEAD responses will always contain the unchanged metadata, Base64-
// encoded, even if it contains non-ASCII characters.
//
// Once the upload is finished, the multipart upload is completed, resulting in
// the entire file being stored in the bucket. The info object, containing
// meta data is not deleted. It is recommended to copy the finished upload to
// another bucket to avoid it being deleted by the Termination extension.
//
// If an upload is about to being terminated, the multipart upload is aborted
// which removes all of the uploaded parts from the bucket. In addition, the
// info object is also deleted. If the upload has been finished already, the
// finished object containing the entire upload is also removed.
//
// # Considerations
//
// In order to support tus' principle of resumable upload, S3's Multipart-Uploads
// are internally used.
//
// When receiving a PATCH request, its body will be temporarily stored on disk.
// This requirement has been made to ensure the minimum size of a single part
// and to allow the AWS SDK to calculate a checksum. Once the part has been uploaded
// to S3, the temporary file will be removed immediately. Therefore, please
// ensure that the server running this storage backend has enough disk space
// available to hold these caches.
//
// In addition, it must be mentioned that AWS S3 only offers eventual
// consistency (https://docs.aws.amazon.com/AmazonS3/latest/dev/Introduction.html#ConsistencyModel).
// Therefore, it is required to build additional measurements in order to
// prevent concurrent access to the same upload resources which may result in
// data corruption. See handler.LockerDataStore for more information.
package s3store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/tus/tusd/v2/internal/semaphore"
	"github.com/tus/tusd/v2/internal/uid"
	"github.com/tus/tusd/v2/pkg/handler"
	"golang.org/x/sync/errgroup"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// This regular expression matches every character which is not
// considered valid into a header value according to RFC2616.
var nonPrintableRegexp = regexp.MustCompile(`[^\x09\x20-\x7E]`)

// errIncompleteUpload is used when a client attempts to download an incomplete upload
var errIncompleteUpload = handler.NewError("ERR_INCOMPLETE_UPLOAD", "cannot stream non-finished upload", http.StatusBadRequest)

// See the handler.DataStore interface for documentation about the different
// methods.
type S3Store struct {
	// Bucket used to store the data in, e.g. "tusdstore.example.com"
	Bucket string
	// ObjectPrefix is prepended to the name of each S3 object that is created
	// to store uploaded files. It can be used to create a pseudo-directory
	// structure in the bucket, e.g. "path/to/my/uploads".
	ObjectPrefix string
	// MetadataObjectPrefix is prepended to the name of each .info and .part S3
	// object that is created. If it is not set, then ObjectPrefix is used.
	MetadataObjectPrefix string
	// Service specifies an interface used to communicate with the S3 backend.
	// Usually, this is an instance of github.com/aws/aws-sdk-go-v2/service/s3.Client
	// (https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/service/s3#Client).
	Service S3API
	// MaxPartSize specifies the maximum size of a single part uploaded to S3
	// in bytes. This value must be bigger than MinPartSize! In order to
	// choose the correct number, two things have to be kept in mind:
	//
	// If this value is too big and uploading the part to S3 is interrupted
	// expectedly, the entire part is discarded and the end user is required
	// to resume the upload and re-upload the entire big part. In addition, the
	// entire part must be written to disk before submitting to S3.
	//
	// If this value is too low, a lot of requests to S3 may be made, depending
	// on how fast data is coming in. This may result in an eventual overhead.
	MaxPartSize int64
	// MinPartSize specifies the minimum size of a single part uploaded to S3
	// in bytes. This number needs to match with the underlying S3 backend or else
	// uploaded parts will be reject. AWS S3, for example, uses 5MB for this value.
	MinPartSize int64
	// PreferredPartSize specifies the preferred size of a single part uploaded to
	// S3. S3Store will attempt to slice the incoming data into parts with this
	// size whenever possible. In some cases, smaller parts are necessary, so
	// not every part may reach this value. The PreferredPartSize must be inside the
	// range of MinPartSize to MaxPartSize.
	PreferredPartSize int64
	// MaxMultipartParts is the maximum number of parts an S3 multipart upload is
	// allowed to have according to AWS S3 API specifications.
	// See: http://docs.aws.amazon.com/AmazonS3/latest/dev/qfacts.html
	MaxMultipartParts int64
	// MaxObjectSize is the maximum size an S3 Object can have according to S3
	// API specifications. See link above.
	MaxObjectSize int64
	// MaxBufferedParts is the number of additional parts that can be received from
	// the client and stored on disk while a part is being uploaded to S3. This
	// can help improve throughput by not blocking the client while tusd is
	// communicating with the S3 API, which can have unpredictable latency.
	MaxBufferedParts int64
	// TemporaryDirectory is the path where S3Store will create temporary files
	// on disk during the upload. An empty string ("", the default value) will
	// cause S3Store to use the operating system's default temporary directory.
	TemporaryDirectory string
	// DisableContentHashes instructs the S3Store to not calculate the MD5 and SHA256
	// hashes when uploading data to S3. These hashes are used for file integrity checks
	// and for authentication. However, these hashes also consume a significant amount of
	// CPU, so it might be desirable to disable them.
	// Note that this property is experimental and might be removed in the future!
	DisableContentHashes bool

	// uploadSemaphore limits the number of concurrent multipart part uploads to S3.
	uploadSemaphore semaphore.Semaphore

	// requestDurationMetric holds the prometheus instance for storing the request durations.
	requestDurationMetric *prometheus.SummaryVec

	// diskWriteDurationMetric holds the prometheus instance for storing the time it takes to write chunks to disk.
	diskWriteDurationMetric prometheus.Summary

	// uploadSemaphoreDemandMetric holds the prometheus instance for storing the demand on the upload semaphore
	uploadSemaphoreDemandMetric prometheus.Gauge

	// uploadSemaphoreLimitMetric holds the prometheus instance for storing the limit on the upload semaphore
	uploadSemaphoreLimitMetric prometheus.Gauge
}

// The labels to use for observing and storing request duration. One label per operation.
const (
	metricGetInfoObject           = "get_info_object"
	metricPutInfoObject           = "put_info_object"
	metricCreateMultipartUpload   = "create_multipart_upload"
	metricCompleteMultipartUpload = "complete_multipart_upload"
	metricUploadPart              = "upload_part"
	metricListParts               = "list_parts"
	metricHeadPartObject          = "head_part_object"
	metricGetPartObject           = "get_part_object"
	metricPutPartObject           = "put_part_object"
	metricDeletePartObject        = "delete_part_object"
)

type S3API interface {
	PutObject(ctx context.Context, input *s3.PutObjectInput, opt ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	ListParts(ctx context.Context, input *s3.ListPartsInput, opt ...func(*s3.Options)) (*s3.ListPartsOutput, error)
	UploadPart(ctx context.Context, input *s3.UploadPartInput, opt ...func(*s3.Options)) (*s3.UploadPartOutput, error)
	GetObject(ctx context.Context, input *s3.GetObjectInput, opt ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	HeadObject(ctx context.Context, input *s3.HeadObjectInput, opt ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
	CreateMultipartUpload(ctx context.Context, input *s3.CreateMultipartUploadInput, opt ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error)
	AbortMultipartUpload(ctx context.Context, input *s3.AbortMultipartUploadInput, opt ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error)
	DeleteObject(ctx context.Context, input *s3.DeleteObjectInput, opt ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
	DeleteObjects(ctx context.Context, input *s3.DeleteObjectsInput, opt ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error)
	CompleteMultipartUpload(ctx context.Context, input *s3.CompleteMultipartUploadInput, opt ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error)
	UploadPartCopy(ctx context.Context, input *s3.UploadPartCopyInput, opt ...func(*s3.Options)) (*s3.UploadPartCopyOutput, error)
}

// New constructs a new storage using the supplied bucket and service object.
func New(bucket string, service S3API) S3Store {
	requestDurationMetric := prometheus.NewSummaryVec(prometheus.SummaryOpts{
		Name:       "tusd_s3_request_duration_ms",
		Help:       "Duration of requests sent to S3 in milliseconds per operation",
		Objectives: map[float64]float64{0.5: 0.05, 0.9: 0.01, 0.99: 0.001},
	}, []string{"operation"})

	diskWriteDurationMetric := prometheus.NewSummary(prometheus.SummaryOpts{
		Name:       "tusd_s3_disk_write_duration_ms",
		Help:       "Duration of chunk writes to disk in milliseconds",
		Objectives: map[float64]float64{0.5: 0.05, 0.9: 0.01, 0.99: 0.001},
	})

	uploadSemaphoreDemandMetric := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tusd_s3_upload_semaphore_demand",
		Help: "Number of goroutines wanting to acquire the upload lock or having it acquired",
	})

	uploadSemaphoreLimitMetric := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tusd_s3_upload_semaphore_limit",
		Help: "Limit of concurrent acquisitions of upload semaphore",
	})

	store := S3Store{
		Bucket:                      bucket,
		Service:                     service,
		MaxPartSize:                 5 * 1024 * 1024 * 1024,
		MinPartSize:                 5 * 1024 * 1024,
		PreferredPartSize:           50 * 1024 * 1024,
		MaxMultipartParts:           10000,
		MaxObjectSize:               5 * 1024 * 1024 * 1024 * 1024,
		MaxBufferedParts:            20,
		TemporaryDirectory:          "",
		requestDurationMetric:       requestDurationMetric,
		diskWriteDurationMetric:     diskWriteDurationMetric,
		uploadSemaphoreDemandMetric: uploadSemaphoreDemandMetric,
		uploadSemaphoreLimitMetric:  uploadSemaphoreLimitMetric,
	}

	store.SetConcurrentPartUploads(10)
	return store
}

// SetConcurrentPartUploads changes the limit on how many concurrent part uploads to S3 are allowed.
func (store *S3Store) SetConcurrentPartUploads(limit int) {
	store.uploadSemaphore = semaphore.New(limit)
	store.uploadSemaphoreLimitMetric.Set(float64(limit))
}

// UseIn sets this store as the core data store in the passed composer and adds
// all possible extension to it.
func (store S3Store) UseIn(composer *handler.StoreComposer) {
	composer.UseCore(store)
	composer.UseTerminater(store)
	composer.UseConcater(store)
	composer.UseLengthDeferrer(store)
	composer.UseContentServer(store)
}

func (store S3Store) RegisterMetrics(registry prometheus.Registerer) {
	registry.MustRegister(store.requestDurationMetric)
	registry.MustRegister(store.diskWriteDurationMetric)
	registry.MustRegister(store.uploadSemaphoreDemandMetric)
	registry.MustRegister(store.uploadSemaphoreLimitMetric)
}

func (store S3Store) observeRequestDuration(start time.Time, label string) {
	elapsed := time.Since(start)
	ms := float64(elapsed.Nanoseconds() / int64(time.Millisecond))

	store.requestDurationMetric.WithLabelValues(label).Observe(ms)
}

type s3Upload struct {
	// uploadId is the ID for the tus upload. Might be customized by pre-create hook.
	// Its value does not include MetadataObjectPrefix nor ObjectPrefix.
	uploadId string
	// objectKey is the object key under which we save the final file. Might be customized by pre-create hook.
	// Its value already includes ObjectPrefix, if that's set.
	objectKey string
	// objectBucket is the bucket in which the final file is saved. Might be customized by pre-create hook.
	// The .info and .part files are always stored in `store.Bucket`
	objectBucket string
	// multipartId is the ID given by S3 to us for the multipart upload.
	multipartId string

	store *S3Store

	// info stores the upload's current FileInfo struct. Never read or write to it directly but instead use
	// the GetInfo and writeInfo functions.
	info handler.FileInfo

	// parts collects all parts for this upload. It will be nil if info is nil as well.
	parts []*s3Part
	// incompletePartSize is the size of an incomplete part object, if one exists. It will be 0 if info is nil as well.
	incompletePartSize int64
}

// s3Part represents a single part of a S3 multipart upload.
type s3Part struct {
	number int32
	size   int64
	etag   string
}

func (store S3Store) NewUpload(ctx context.Context, info handler.FileInfo) (handler.Upload, error) {
	// an upload larger than MaxObjectSize must throw an error
	if info.Size > store.MaxObjectSize {
		return nil, fmt.Errorf("s3store: upload size of %v bytes exceeds MaxObjectSize of %v bytes", info.Size, store.MaxObjectSize)
	}

	if info.ID == "" {
		info.ID = uid.Uid()
	}
	uploadId := info.ID

	// objectKey is the key under which the final object is stored. By default,
	// it matches the upload ID but might also be customized by the pre-create hook.
	// It must also include the optional object prefix.
	var objectKey string
	if info.Storage != nil && info.Storage["Key"] != "" {
		objectKey = info.Storage["Key"]
	} else {
		objectKey = info.ID
	}

	// If a pre-create hook derives the ID or object key from client input, the key
	// must not let this upload's objects overlap with those of another upload.
	if err := validateObjectID(objectKey); err != nil {
		return nil, err
	}
	objectKey = store.keyWithPrefix(objectKey)

	// Destination bucket can also be customized by pre-create. It's used for the multipart
	// upload itself, while the info and part files always go into the bucket configured in the store.
	var objectBucket string
	if info.Storage != nil && info.Storage["Bucket"] != "" {
		objectBucket = info.Storage["Bucket"]
	} else {
		objectBucket = store.Bucket
	}

	// Convert meta data into a map of pointers for AWS Go SDK, sigh.
	metadata := make(map[string]string, len(info.MetaData))
	for key, value := range info.MetaData {
		metadata[key] = nonPrintableRegexp.ReplaceAllString(value, "?")
	}

	// Create the actual multipart upload
	t := time.Now()
	multipartUploadInput := &s3.CreateMultipartUploadInput{
		Bucket:   aws.String(objectBucket),
		Key:      aws.String(objectKey),
		Metadata: metadata,
	}
	if fileType, found := info.MetaData["filetype"]; found {
		multipartUploadInput.ContentType = aws.String(fileType)
	}
	res, err := store.Service.CreateMultipartUpload(ctx, multipartUploadInput)
	store.observeRequestDuration(t, metricCreateMultipartUpload)
	if err != nil {
		return nil, fmt.Errorf("s3store: unable to create multipart upload:\n%s", err)
	}

	multipartId := *res.UploadId
	info.Storage = map[string]string{
		"Type":            "s3store",
		"Bucket":          objectBucket,
		"Key":             objectKey,
		"MultipartUpload": multipartId,
	}

	upload := &s3Upload{uploadId, objectKey, objectBucket, multipartId, &store, info, []*s3Part{}, 0}
	err = upload.writeInfo(ctx, info)
	if err != nil {
		return nil, fmt.Errorf("s3store: unable to create info file:\n%s", err)
	}

	return upload, nil
}

func (store S3Store) GetUpload(ctx context.Context, uploadId string) (handler.Upload, error) {
	objectKey, objectBucket, multipartId, info, parts, incompletePartSize, err := store.fetchInfo(ctx, uploadId, nil)
	if err != nil {
		// Currently, s3store stores the multipart ID in the info object. However, in the past the
		// multipart ID was part of the upload ID, which consisted of the object ID and multipart ID
		// combined by a `+`. To maintain backwards compatibility with uploads there were created using
		// previous tusd versions, we try to load an upload using the previous schema if we couldn't load
		// an upload using the new schema.
		// Note: LastIndex is used as the upload ID might also contain a plus sign on its own.
		lastPlusIndex := strings.LastIndex(uploadId, "+")
		if errors.Is(err, handler.ErrNotFound) && lastPlusIndex != -1 {
			fallbackMultipartId := uploadId[lastPlusIndex+1:]
			uploadId = uploadId[:lastPlusIndex]
			objectKey, objectBucket, multipartId, info, parts, incompletePartSize, err = store.fetchInfo(ctx, uploadId, &fallbackMultipartId)
			if err != nil {
				return nil, err
			}
		} else {
			return nil, err
		}
	}

	return &s3Upload{uploadId, objectKey, objectBucket, multipartId, &store, info, parts, incompletePartSize}, nil
}

func (store S3Store) AsTerminatableUpload(upload handler.Upload) handler.TerminatableUpload {
	return upload.(*s3Upload)
}

func (store S3Store) AsLengthDeclarableUpload(upload handler.Upload) handler.LengthDeclarableUpload {
	return upload.(*s3Upload)
}

func (store S3Store) AsConcatableUpload(upload handler.Upload) handler.ConcatableUpload {
	return upload.(*s3Upload)
}

func (upload *s3Upload) writeInfo(ctx context.Context, info handler.FileInfo) error {
	store := upload.store

	upload.info = info

	infoJson, err := json.Marshal(info)
	if err != nil {
		return err
	}

	// Create object on S3 containing information about the file
	t := time.Now()
	_, err = store.Service.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(store.Bucket),
		Key:           store.metadataKeyWithPrefix(upload.uploadId + ".info"),
		Body:          bytes.NewReader(infoJson),
		ContentLength: aws.Int64(int64(len(infoJson))),
	})
	store.observeRequestDuration(t, metricPutInfoObject)

	return err
}

func (upload *s3Upload) WriteChunk(ctx context.Context, offset int64, src io.Reader) (int64, error) {
	store := upload.store

	// Check if we have an incomplete part that we must prepend.
	var bytesFromIncompletePart int64
	if upload.incompletePartSize > 0 {
		incompletePartFile, err := store.downloadIncompletePartForUpload(ctx, upload.uploadId)
		if err != nil {
			return 0, err
		}
		if incompletePartFile == nil {
			return 0, fmt.Errorf("s3store: Expected an incomplete part file but did not get any")
		}
		defer cleanUpTempFile(incompletePartFile)

		if err := store.deleteIncompletePartForUpload(ctx, upload.uploadId); err != nil {
			return 0, err
		}
		// The ".part" object is gone now. Reset `incompletePartSize` so a
		// FinishUpload later in this same request (on this same upload object)
		// does not act on a stale non-zero value. uploadParts below re-sets it
		// if it parks a new incomplete part.
		bytesFromIncompletePart = upload.incompletePartSize
		upload.incompletePartSize = 0

		// Prepend an incomplete part and adapt the offset
		src = io.MultiReader(incompletePartFile, src)
		offset = offset - bytesFromIncompletePart
	}

	bytesUploaded, err := upload.uploadParts(ctx, offset, src)

	// The size of the incomplete part should not be counted, because the
	// process of the incomplete part should be fully transparent to the user.
	bytesUploaded = max(bytesUploaded-bytesFromIncompletePart, 0)

	upload.info.Offset += bytesUploaded

	return bytesUploaded, err
}

func (upload *s3Upload) uploadParts(ctx context.Context, offset int64, src io.Reader) (int64, error) {
	store := upload.store

	size := upload.info.Size
	bytesUploaded := int64(0)
	optimalPartSize, err := store.calcOptimalPartSize(size)
	if err != nil {
		return 0, err
	}

	numParts := len(upload.parts)
	nextPartNum := int32(numParts + 1)

	partProducer, fileChan := newS3PartProducer(src, store.MaxBufferedParts, store.TemporaryDirectory, store.diskWriteDurationMetric)

	producerCtx, cancelProducer := context.WithCancel(ctx)
	defer func() {
		cancelProducer()
		partProducer.closeUnreadFiles()
	}()
	go partProducer.produce(producerCtx, optimalPartSize)

	var eg errgroup.Group

	for {
		// We acquire the semaphore before starting the goroutine to avoid
		// starting many goroutines, most of which are just waiting for the lock.
		// We also acquire the semaphore before reading from the channel to reduce
		// the number of part files are laying around on disk without being used.
		upload.store.acquireUploadSemaphore()
		fileChunk, more := <-fileChan
		if !more {
			upload.store.releaseUploadSemaphore()
			break
		}

		partfile := fileChunk.reader
		partsize := fileChunk.size
		closePart := fileChunk.closeReader

		isFinalChunk := !upload.info.SizeIsDeferred && (size == offset+bytesUploaded+partsize)
		if partsize >= store.MinPartSize || isFinalChunk {
			part := &s3Part{
				etag:   "",
				size:   partsize,
				number: nextPartNum,
			}
			upload.parts = append(upload.parts, part)

			eg.Go(func() error {
				defer upload.store.releaseUploadSemaphore()

				t := time.Now()
				uploadPartInput := &s3.UploadPartInput{
					Bucket:     aws.String(upload.objectBucket),
					Key:        aws.String(upload.objectKey),
					UploadId:   aws.String(upload.multipartId),
					PartNumber: aws.Int32(part.number),
				}
				etag, err := upload.putPartForUpload(ctx, uploadPartInput, partfile, part.size)
				store.observeRequestDuration(t, metricUploadPart)
				if err == nil {
					part.etag = etag
				}

				cerr := closePart()
				if err != nil {
					return err
				}
				if cerr != nil {
					return cerr
				}
				return nil
			})
		} else {
			eg.Go(func() error {
				defer upload.store.releaseUploadSemaphore()

				err := store.putIncompletePartForUpload(ctx, upload.uploadId, partfile)
				if err == nil {
					upload.incompletePartSize = partsize
				}

				cerr := closePart()
				if err != nil {
					return err
				}
				if cerr != nil {
					return cerr
				}
				return nil
			})
		}

		bytesUploaded += partsize
		nextPartNum += 1
	}

	uploadErr := eg.Wait()
	if uploadErr != nil {
		return 0, uploadErr
	}

	return bytesUploaded, partProducer.err
}

func cleanUpTempFile(file *os.File) {
	file.Close()
	os.Remove(file.Name())
}

func (upload *s3Upload) putPartForUpload(ctx context.Context, uploadPartInput *s3.UploadPartInput, file io.ReadSeeker, size int64) (string, error) {
	if !upload.store.DisableContentHashes {
		// By default, use the traditional approach to upload data
		uploadPartInput.Body = file
		res, err := upload.store.Service.UploadPart(ctx, uploadPartInput)
		if err != nil {
			return "", err
		}
		return *res.ETag, nil
	} else {
		// Experimental feature to prevent the AWS SDK from calculating the SHA256 hash
		// for the parts we upload to S3.
		// We compute the presigned URL without the body attached and then send the request
		// on our own. This way, the body is not included in the SHA256 calculation.
		s3Client, ok := upload.store.Service.(*s3.Client)
		if !ok {
			return "", fmt.Errorf("s3store: failed to cast S3 service for presigning")
		}

		presignClient := s3.NewPresignClient(s3Client)

		s3Req, err := presignClient.PresignUploadPart(ctx, uploadPartInput, func(opts *s3.PresignOptions) {
			opts.Expires = 15 * time.Minute
		})
		if err != nil {
			return "", fmt.Errorf("s3store: failed to presign UploadPart: %s", err)
		}

		req, err := http.NewRequest("PUT", s3Req.URL, file)
		if err != nil {
			return "", err
		}

		// Set the Content-Length manually to prevent the usage of Transfer-Encoding: chunked,
		// which is not supported by AWS S3.
		req.ContentLength = size

		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", err
		}
		defer res.Body.Close()

		if res.StatusCode != 200 {
			buf := new(strings.Builder)
			io.Copy(buf, res.Body)
			return "", fmt.Errorf("s3store: unexpected response code %d for presigned upload: %s", res.StatusCode, buf.String())
		}

		return res.Header.Get("ETag"), nil
	}
}

func (upload *s3Upload) GetInfo(ctx context.Context) (info handler.FileInfo, err error) {
	return upload.info, nil
}

func (store S3Store) fetchInfo(ctx context.Context, uploadId string, fallbackMultipartId *string) (objectKey string, objectBucket string, multipartId string, info handler.FileInfo, parts []*s3Part, incompletePartSize int64, err error) {
	// Start by fetching the file info stored in a separate object.
	t := time.Now()
	res, infoErr := store.Service.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(store.Bucket),
		Key:    store.metadataKeyWithPrefix(uploadId + ".info"),
	})
	if infoErr != nil {
		// If the info file is not found, we consider the upload to be non-existant
		if isAwsError[*types.NoSuchKey](infoErr) {
			err = handler.ErrNotFound
		} else {
			err = fmt.Errorf("s3store: failed to get info object: %w", infoErr)
		}
		return
	}
	store.observeRequestDuration(t, metricGetInfoObject)

	if jsonErr := json.NewDecoder(res.Body).Decode(&info); jsonErr != nil {
		err = fmt.Errorf("s3store: failed to decode info object: %w", jsonErr)
		return
	}

	if info.Storage != nil && info.Storage["Key"] != "" {
		// Note: We do not need to add the prefix using store.keyWithPrefix because
		// the value written by NewUpload already includes the prefix.
		objectKey = info.Storage["Key"]
	} else {
		// If the info file does not include the object ID, fallback to using
		// the upload ID, as was the default in earlier versions.
		// Note: We add the prefix via store.keyWithPrefix because the ID does not include it.
		objectKey = store.keyWithPrefix(uploadId)
	}

	if info.Storage != nil && info.Storage["Bucket"] != "" {
		objectBucket = info.Storage["Bucket"]
	} else {
		objectBucket = store.Bucket
	}

	if info.Storage != nil && info.Storage["MultipartUpload"] != "" {
		multipartId = info.Storage["MultipartUpload"]
	} else if fallbackMultipartId != nil {
		// If the info file does not include the multipart ID, we try to use
		// the provided fallback or fail entirely.
		multipartId = *fallbackMultipartId
	} else {
		err = errors.New("s3store: upload is missing multipart ID and in invalid state")
	}

	// Here, we just found a info file. Now we can check the multipart upload and
	// any incomplete part concurrently. We store all errors in here and handle
	// them all together once the wait group is done.
	var wg sync.WaitGroup
	wg.Add(2)
	var partsErr error
	var incompletePartSizeErr error

	go func() {
		defer wg.Done()

		// Get uploaded parts and their offset
		parts, partsErr = store.listAllParts(ctx, objectKey, objectBucket, multipartId)
	}()

	go func() {
		defer wg.Done()

		// Get size of optional incomplete part file.
		incompletePartSize, incompletePartSizeErr = store.headIncompletePartForUpload(ctx, uploadId)
	}()

	wg.Wait()

	// Finally, after all requests are complete, let's handle the errors
	if partsErr != nil {
		// Check if the error is caused by the multipart upload not being found. This happens
		// when the multipart upload has already been completed or aborted. Since
		// we already found the info object, we know that the upload has been
		// completed and therefore can ensure the the offset is the size.
		// AWS S3 returns NoSuchUpload, but other implementations, such as DigitalOcean
		// Spaces, can also return NoSuchKey.

		// The AWS Go SDK v2 has a bug where types.NoSuchUpload is not returned,
		// so we also need to check the error code itself.
		// See https://github.com/aws/aws-sdk-go-v2/issues/1635
		// In addition, S3-compatible storages, like DigitalOcean Spaces, might cause
		// types.NoSuchKey to not be returned as well.
		if isAwsError[*types.NoSuchUpload](partsErr) || isAwsErrorCode(partsErr, "NoSuchUpload") || isAwsError[*types.NoSuchKey](partsErr) || isAwsErrorCode(partsErr, "NoSuchKey") {
			info.Offset = info.Size
			err = nil
		} else {
			err = fmt.Errorf("s3store: failed to list parts: %w", partsErr)
		}
		return
	}

	if incompletePartSizeErr != nil {
		err = fmt.Errorf("s3store: failed to head incomplete part: %w", incompletePartSizeErr)
		return
	}

	// The offset is the sum of all part sizes and the size of the incomplete part file.
	offset := incompletePartSize
	for _, part := range parts {
		offset += part.size
	}

	info.Offset = offset

	return
}

func (upload s3Upload) GetReader(ctx context.Context) (io.ReadCloser, error) {
	// If the uplload is not yet complete, we cannot download the file. There is no way to retrieve
	// the content of an incomplete multipart upload.
	isComplete := !upload.info.SizeIsDeferred && upload.info.Offset == upload.info.Size
	if !isComplete {
		return nil, handler.NewError("ERR_INCOMPLETE_UPLOAD", "cannot stream non-finished upload", http.StatusBadRequest)
	}

	store := upload.store
	res, err := store.Service.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(upload.objectBucket),
		Key:    aws.String(upload.objectKey),
	})
	if err != nil {
		// Note: We do not check for NoSuchKey here on purpose. If the object cannot be found
		// but we expect it to be there, then we should error out with a 500, not a 404.
		return nil, fmt.Errorf("s3store: failed to fetch object: %w", err)
	}

	return res.Body, nil
}

func (upload s3Upload) Terminate(ctx context.Context) error {
	store := upload.store

	var wg sync.WaitGroup
	wg.Add(3)
	errCh := make(chan error, 4)

	go func() {
		defer wg.Done()

		// Abort the multipart upload
		_, err := store.Service.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
			Bucket:   aws.String(upload.objectBucket),
			Key:      aws.String(upload.objectKey),
			UploadId: aws.String(upload.multipartId),
		})
		if err != nil && !isAwsError[*types.NoSuchUpload](err) {
			errCh <- err
		}
	}()

	go func() {
		defer wg.Done()

		// Delete the object itself
		_, err := store.Service.DeleteObject(ctx, &s3.DeleteObjectInput{
			Bucket: aws.String(upload.objectBucket),
			Key:    aws.String(upload.objectKey),
		})

		if isAwsError[*types.NoSuchKey](err) || isAwsErrorCode(err, "NoSuchKey") {
			err = nil
		}

		if err != nil {
			errCh <- err
		}
	}()

	go func() {
		defer wg.Done()

		// Delete the info and part files
		res, err := store.Service.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(store.Bucket),
			Delete: &types.Delete{
				Objects: []types.ObjectIdentifier{
					{
						Key: store.metadataKeyWithPrefix(upload.uploadId + ".part"),
					},
					{
						Key: store.metadataKeyWithPrefix(upload.uploadId + ".info"),
					},
				},
				Quiet: aws.Bool(true),
			},
		})
		if err != nil {
			errCh <- err
			return
		}

		for _, s3Err := range res.Errors {
			if *s3Err.Code != "NoSuchKey" {
				errCh <- fmt.Errorf("AWS S3 Error (%s) for object %s: %s", *s3Err.Code, *s3Err.Key, *s3Err.Message)
			}
		}
	}()

	wg.Wait()

	close(errCh)
	errs := make([]error, 0, 4)
	for err := range errCh {
		errs = append(errs, err)
	}

	return errors.Join(errs...)
}

func (upload s3Upload) FinishUpload(ctx context.Context) error {
	store := upload.store

	// Uploaded parts and whether an incomplete part is lingering.
	info := upload.info
	parts := upload.parts
	incompletePartSize := upload.incompletePartSize

	// A sub-MinPartSize tail can be parked in a ".part" object instead of a real
	// multipart part (e.g. a deferred-length upload whose final chunk was written
	// while the length was still deferred). Completing without it would silently
	// drop its bytes, so when such an incomplete part lingers, use the now-known
	// declared size to decide what to do with it. When there is no incomplete part
	// (the common case, and the concatenation path, which builds parts without
	// real sizes), complete with the multipart parts as-is.
	if incompletePartSize > 0 {
		var partsSize int64
		for _, part := range parts {
			partsSize += part.size
		}

		switch {
		case partsSize == info.Size:
			// The declared size is already covered by the multipart parts, so the
			// leftover incomplete part is stale (e.g. a completion that was retried
			// after the part was promoted but before the ".part" object was deleted).
			// Remove it, but do not promote it again.
			if err := store.deleteIncompletePartForUpload(ctx, upload.uploadId); err != nil {
				return err
			}
		case partsSize+incompletePartSize == info.Size:
			// Promote the parked tail into a real final part before completing.
			incompletePartFile, err := store.downloadIncompletePartForUpload(ctx, upload.uploadId)
			if err != nil {
				return err
			}
			if incompletePartFile == nil {
				return fmt.Errorf("s3store: expected an incomplete part file for upload %s but did not get any", upload.uploadId)
			}
			defer cleanUpTempFile(incompletePartFile)

			// Number the promoted part after the last real part. Using the last
			// part's number (rather than len(parts)) keeps this robust to any gaps
			// in what ListParts returned.
			partNumber := int32(1)
			if len(parts) > 0 {
				partNumber = parts[len(parts)-1].number + 1
			}

			t := time.Now()
			etag, err := upload.putPartForUpload(ctx, &s3.UploadPartInput{
				Bucket:     aws.String(store.Bucket),
				Key:        aws.String(upload.objectKey),
				UploadId:   aws.String(upload.multipartId),
				PartNumber: aws.Int32(partNumber),
			}, incompletePartFile, incompletePartSize)
			store.observeRequestDuration(t, metricUploadPart)
			if err != nil {
				return err
			}

			parts = append(parts, &s3Part{
				etag:   etag,
				number: partNumber,
				size:   incompletePartSize,
			})

			if err := store.deleteIncompletePartForUpload(ctx, upload.uploadId); err != nil {
				return err
			}
		default:
			return fmt.Errorf("s3store: cannot finish upload %s: multipart parts (%d bytes) plus incomplete part (%d bytes) do not match the declared size (%d bytes)", upload.uploadId, partsSize, incompletePartSize, info.Size)
		}
	}

	if len(parts) == 0 {
		// AWS expects at least one part to be present when completing the multipart
		// upload. So if the tus upload has a size of 0, we create an empty part
		// and use that for completing the multipart upload.
		res, err := store.Service.UploadPart(ctx, &s3.UploadPartInput{
			Bucket:     aws.String(upload.objectBucket),
			Key:        aws.String(upload.objectKey),
			UploadId:   aws.String(upload.multipartId),
			PartNumber: aws.Int32(1),
			Body:       bytes.NewReader([]byte{}),
		})
		if err != nil {
			return err
		}

		upload.parts = []*s3Part{
			{
				etag:   *res.ETag,
				number: 1,
				size:   0,
			},
		}

	}

	// Transform the []*s3.Part slice to a []*s3.CompletedPart slice for the next
	// request.
	completedParts := make([]types.CompletedPart, len(upload.parts))

	for index, part := range upload.parts {
		completedParts[index] = types.CompletedPart{
			ETag:       aws.String(part.etag),
			PartNumber: aws.Int32(part.number),
		}
	}

	t := time.Now()
	_, err := store.Service.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:   aws.String(upload.objectBucket),
		Key:      aws.String(upload.objectKey),
		UploadId: aws.String(upload.multipartId),
		MultipartUpload: &types.CompletedMultipartUpload{
			Parts: completedParts,
		},
	})
	store.observeRequestDuration(t, metricCompleteMultipartUpload)

	return err
}

func (upload *s3Upload) ConcatUploads(ctx context.Context, partialUploads []handler.Upload) error {
	hasSmallPart := false
	for _, partialUpload := range partialUploads {
		info, err := partialUpload.GetInfo(ctx)
		if err != nil {
			return err
		}

		if info.Size < upload.store.MinPartSize {
			hasSmallPart = true
		}
	}

	// If one partial upload is smaller than the the minimum part size for an S3
	// Multipart Upload, we cannot use S3 Multipart Uploads for concatenating all
	// the files.
	// So instead we have to download them and concat them on disk.
	if hasSmallPart {
		return upload.concatUsingDownload(ctx, partialUploads)
	} else {
		return upload.concatUsingMultipart(ctx, partialUploads)
	}
}

func (upload *s3Upload) concatUsingDownload(ctx context.Context, partialUploads []handler.Upload) error {
	store := upload.store

	// Create a temporary file for holding the concatenated data
	file, err := os.CreateTemp(store.TemporaryDirectory, "tusd-s3-concat-tmp-")
	if err != nil {
		return err
	}
	defer cleanUpTempFile(file)

	// Download each part and append it to the temporary file
	for _, partialUpload := range partialUploads {
		partialS3Upload := partialUpload.(*s3Upload)

		res, err := store.Service.GetObject(ctx, &s3.GetObjectInput{
			Bucket: aws.String(partialS3Upload.objectBucket),
			Key:    aws.String(partialS3Upload.objectKey),
		})
		if err != nil {
			return err
		}
		defer res.Body.Close()

		if _, err := io.Copy(file, res.Body); err != nil {
			return err
		}
	}

	// Seek to the beginning of the file, so the entire file is being uploaded
	if _, err := file.Seek(0, 0); err != nil {
		return err
	}

	// Upload the entire file to S3
	_, err = store.Service.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(upload.objectBucket),
		Key:    aws.String(upload.objectKey),
		Body:   file,
	})
	if err != nil {
		return err
	}

	// Finally, abort the multipart upload since it will no longer be used.
	// This happens asynchronously since we do not need to wait for the result.
	// Also, the error is ignored on purpose as it does not change the outcome of
	// the request.
	go func() {
		store.Service.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
			Bucket:   aws.String(upload.objectBucket),
			Key:      aws.String(upload.objectKey),
			UploadId: aws.String(upload.multipartId),
		})
	}()

	return nil
}

func (upload *s3Upload) concatUsingMultipart(ctx context.Context, partialUploads []handler.Upload) error {
	store := upload.store

	upload.parts = make([]*s3Part, len(partialUploads))

	// Copy partial uploads concurrently
	var eg errgroup.Group
	for i, partialUpload := range partialUploads {

		// Part numbers must be in the range of 1 to 10000, inclusive. Since
		// slice indexes start at 0, we add 1 to ensure that i >= 1.
		partNumber := int32(i + 1)
		partialS3Upload := partialUpload.(*s3Upload)

		eg.Go(func() error {
			res, err := store.Service.UploadPartCopy(ctx, &s3.UploadPartCopyInput{
				Bucket:     aws.String(upload.objectBucket),
				Key:        aws.String(upload.objectKey),
				UploadId:   aws.String(upload.multipartId),
				PartNumber: aws.Int32(partNumber),
				CopySource: aws.String(partialS3Upload.objectBucket + "/" + partialS3Upload.objectKey),
			})
			if err != nil {
				return err
			}

			upload.parts[partNumber-1] = &s3Part{
				number: partNumber,
				size:   -1, // -1 is fine here bcause FinishUpload does not need this info.
				etag:   *res.CopyPartResult.ETag,
			}

			return nil
		})
	}

	err := eg.Wait()
	if err != nil {
		return err
	}

	return upload.FinishUpload(ctx)
}

func (upload *s3Upload) DeclareLength(ctx context.Context, length int64) error {
	info, err := upload.GetInfo(ctx)
	if err != nil {
		return err
	}
	info.Size = length
	info.SizeIsDeferred = false

	return upload.writeInfo(ctx, info)
}

func (store S3Store) listAllParts(ctx context.Context, objectKey string, objectBucket string, multipartId string) (parts []*s3Part, err error) {
	var partMarker *string
	for {
		t := time.Now()

		// Get uploaded parts
		listPtr, err := store.Service.ListParts(ctx, &s3.ListPartsInput{
			Bucket:           aws.String(objectBucket),
			Key:              aws.String(objectKey),
			UploadId:         aws.String(multipartId),
			PartNumberMarker: partMarker,
		})
		store.observeRequestDuration(t, metricListParts)
		if err != nil {
			return nil, err
		}

		parts = slices.Grow(parts, len(parts)+len((*listPtr).Parts))
		for _, part := range (*listPtr).Parts {
			parts = append(parts, &s3Part{
				number: *part.PartNumber,
				size:   *part.Size,
				etag:   *part.ETag,
			})
		}

		if listPtr.IsTruncated != nil && *listPtr.IsTruncated {
			partMarker = listPtr.NextPartNumberMarker
		} else {
			break
		}
	}
	return parts, nil
}

func (store S3Store) downloadIncompletePartForUpload(ctx context.Context, uploadId string) (*os.File, error) {
	t := time.Now()
	incompleteUploadObject, err := store.getIncompletePartForUpload(ctx, uploadId)
	if err != nil {
		return nil, err
	}
	if incompleteUploadObject == nil {
		// We did not find an incomplete upload
		return nil, nil
	}
	defer incompleteUploadObject.Body.Close()

	partFile, err := os.CreateTemp(store.TemporaryDirectory, "tusd-s3-tmp-")
	if err != nil {
		return nil, err
	}
	// On success, the caller takes ownership of the file and is responsible for
	// cleaning it up. On any error, we must remove it here, or it would leak.
	success := false
	defer func() {
		if !success {
			cleanUpTempFile(partFile)
		}
	}()

	n, err := io.Copy(partFile, incompleteUploadObject.Body)
	store.observeRequestDuration(t, metricGetPartObject)
	if err != nil {
		return nil, err
	}
	if n < *incompleteUploadObject.ContentLength {
		return nil, errors.New("short read of incomplete upload")
	}

	_, err = partFile.Seek(0, 0)
	if err != nil {
		return nil, err
	}

	success = true
	return partFile, nil
}

func (store S3Store) getIncompletePartForUpload(ctx context.Context, uploadId string) (*s3.GetObjectOutput, error) {
	obj, err := store.Service.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(store.Bucket),
		Key:    store.metadataKeyWithPrefix(uploadId + ".part"),
	})

	if err != nil && (isAwsError[*types.NoSuchKey](err) || isAwsError[*types.NotFound](err) || isAwsErrorCode(err, "AccessDenied")) || isAwsErrorCode(err, "Forbidden") {
		return nil, nil
	}

	return obj, err
}

func (store S3Store) headIncompletePartForUpload(ctx context.Context, uploadId string) (int64, error) {
	t := time.Now()
	obj, err := store.Service.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(store.Bucket),
		Key:    store.metadataKeyWithPrefix(uploadId + ".part"),
	})
	store.observeRequestDuration(t, metricHeadPartObject)

	if err != nil {
		if isAwsError[*types.NoSuchKey](err) || isAwsError[*types.NotFound](err) || isAwsErrorCode(err, "AccessDenied") || isAwsErrorCode(err, "Forbidden") {
			err = nil
		}
		return 0, err
	}

	return *obj.ContentLength, nil
}

func (store S3Store) putIncompletePartForUpload(ctx context.Context, uploadId string, file io.ReadSeeker) error {
	t := time.Now()
	_, err := store.Service.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(store.Bucket),
		Key:    store.metadataKeyWithPrefix(uploadId + ".part"),
		Body:   file,
	})
	store.observeRequestDuration(t, metricPutPartObject)
	return err
}

func (store S3Store) deleteIncompletePartForUpload(ctx context.Context, uploadId string) error {
	t := time.Now()
	_, err := store.Service.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(store.Bucket),
		Key:    store.metadataKeyWithPrefix(uploadId + ".part"),
	})
	store.observeRequestDuration(t, metricDeletePartObject)
	return err
}

// errInvalidUploadID is returned by NewUpload for IDs whose objects could collide
// with another upload's objects.
var errInvalidUploadID = handler.NewError("ERR_INVALID_UPLOAD_ID", "upload ID must not end in .info or .part (ignoring case and trailing dots and spaces)", http.StatusInternalServerError)

// validateObjectID reports whether an upload with the given object ID could
// store its data in another upload's metadata objects. Upload X stores its data
// in <ObjectPrefix>/X and its metadata in <MetadataObjectPrefix>/X.info and
// <MetadataObjectPrefix>/X.part, where MetadataObjectPrefix defaults to
// ObjectPrefix. An object ID ending in .info or .part would therefore write its
// data into another upload's info object (letting a client control that upload's
// info) or its incomplete part.
//
// The check also applies when a distinct MetadataObjectPrefix is set. Such a
// prefix does not separate the namespaces if one prefix contains the other:
// with ObjectPrefix "uploads" and MetadataObjectPrefix "uploads/meta", the ID
// "meta/X.info" still names X's info object. Data and metadata keys can only
// coincide if the data key ends in .info or .part, so rejecting these suffixes
// is sufficient in every configuration, at no cost for regular IDs.
//
// AWS S3 keys are case-sensitive and not normalized, but S3-compatible servers
// that keep objects as files may map keys onto file systems that ignore case
// or trailing dots and spaces (macOS, Windows). Like filestore, the check
// therefore ignores case and trailing dots/spaces.
func validateObjectID(objectId string) error {
	name := strings.ToLower(strings.TrimRight(objectId, ". "))
	if strings.HasSuffix(name, ".info") || strings.HasSuffix(name, ".part") {
		return errInvalidUploadID
	}
	return nil
}

// isAwsError tests whether an error object is an instance of the AWS error
// specified by its code.
func isAwsError[T error](err error) bool {
	var awsErr T
	return errors.As(err, &awsErr)
}

func isAwsErrorCode(err error, code string) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode() == code
	}
	return false
}

func (store S3Store) calcOptimalPartSize(size int64) (optimalPartSize int64, err error) {
	switch {
	// When upload is smaller or equal to PreferredPartSize, we upload in just one part.
	case size <= store.PreferredPartSize:
		optimalPartSize = store.PreferredPartSize
	// Does the upload fit in MaxMultipartParts parts or less with PreferredPartSize.
	case size <= store.PreferredPartSize*store.MaxMultipartParts:
		optimalPartSize = store.PreferredPartSize
	// Prerequisite: Be aware, that the result of an integer division (x/y) is
	// ALWAYS rounded DOWN, as there are no digits behind the comma.
	// In order to find out, whether we have an exact result or a rounded down
	// one, we can check, whether the remainder of that division is 0 (x%y == 0).
	//
	// So if the result of (size/MaxMultipartParts) is not a rounded down value,
	// then we can use it as our optimalPartSize. But if this division produces a
	// remainder, we have to round up the result by adding +1. Otherwise our
	// upload would not fit into MaxMultipartParts number of parts with that
	// size. We would need an additional part in order to upload everything.
	// While in almost all cases, we could skip the check for the remainder and
	// just add +1 to every result, but there is one case, where doing that would
	// doom our upload. When (MaxObjectSize == MaxPartSize * MaxMultipartParts),
	// by adding +1, we would end up with an optimalPartSize > MaxPartSize.
	// With the current S3 API specifications, we will not run into this problem,
	// but these specs are subject to change, and there are other stores as well,
	// which are implementing the S3 API (e.g. RIAK, Ceph RadosGW), but might
	// have different settings.
	case size%store.MaxMultipartParts == 0:
		optimalPartSize = size / store.MaxMultipartParts
	// Having a remainder larger than 0 means, the float result would have
	// digits after the comma (e.g. be something like 10.9). As a result, we can
	// only squeeze our upload into MaxMultipartParts parts, if we rounded UP
	// this division's result. That is what is happending here. We round up by
	// adding +1, if the prior test for (remainder == 0) did not succeed.
	default:
		optimalPartSize = size/store.MaxMultipartParts + 1
	}

	// optimalPartSize must never exceed MaxPartSize
	if optimalPartSize > store.MaxPartSize {
		return optimalPartSize, fmt.Errorf("calcOptimalPartSize: to upload %v bytes optimalPartSize %v must exceed MaxPartSize %v", size, optimalPartSize, store.MaxPartSize)
	}
	return optimalPartSize, nil
}

func (store S3Store) keyWithPrefix(key string) string {
	prefix := store.ObjectPrefix
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}

	return prefix + key
}

func (store S3Store) metadataKeyWithPrefix(key string) *string {
	prefix := store.MetadataObjectPrefix
	if prefix == "" {
		prefix = store.ObjectPrefix
	}
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}

	return aws.String(prefix + key)
}

func (store S3Store) acquireUploadSemaphore() {
	store.uploadSemaphoreDemandMetric.Inc()
	store.uploadSemaphore.Acquire()
}

func (store S3Store) releaseUploadSemaphore() {
	store.uploadSemaphore.Release()
	store.uploadSemaphoreDemandMetric.Dec()
}
