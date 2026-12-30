package s3store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/require"

	"github.com/tus/tusd/v2/pkg/handler"
)

var errStopped = errors.New("tusd was stopped")

// stoppingS3 keeps objects and one multipart upload in memory. It is as if tusd was stopped
// at the write with the number stopAt: every write from there on fails, reads still work. If
// applied is true, that write still reaches S3.
type stoppingS3 struct {
	S3API // panics for the calls that are not needed here

	objects  map[string][]byte
	metadata map[string]map[string]string
	parts    map[int32][]byte

	calls, stopAt int
	applied       bool
}

func newStoppingS3() *stoppingS3 {
	return &stoppingS3{objects: map[string][]byte{}, metadata: map[string]map[string]string{}, parts: map[int32][]byte{}}
}

func (f *stoppingS3) call(apply func()) error {
	f.calls++
	if f.stopAt == 0 || f.calls < f.stopAt || (f.calls == f.stopAt && f.applied) {
		apply()
	}
	if f.stopAt != 0 && f.calls >= f.stopAt {
		return errStopped
	}
	return nil
}

func (f *stoppingS3) CreateMultipartUpload(context.Context, *s3.CreateMultipartUploadInput, ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error) {
	return &s3.CreateMultipartUploadOutput{UploadId: aws.String("multipartId")}, nil
}

func (f *stoppingS3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	body, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	return &s3.PutObjectOutput{}, f.call(func() {
		f.objects[*in.Key] = body
		f.metadata[*in.Key] = in.Metadata
	})
}

func (f *stoppingS3) UploadPart(_ context.Context, in *s3.UploadPartInput, _ ...func(*s3.Options)) (*s3.UploadPartOutput, error) {
	body, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	return &s3.UploadPartOutput{ETag: aws.String("etag")}, f.call(func() { f.parts[*in.PartNumber] = body })
}

func (f *stoppingS3) DeleteObject(_ context.Context, in *s3.DeleteObjectInput, _ ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	return &s3.DeleteObjectOutput{}, f.call(func() { delete(f.objects, *in.Key) })
}

func (f *stoppingS3) CompleteMultipartUpload(_ context.Context, in *s3.CompleteMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error) {
	for _, part := range in.MultipartUpload.Parts {
		if _, ok := f.parts[*part.PartNumber]; !ok {
			return nil, errors.New("InvalidPart")
		}
	}
	return &s3.CompleteMultipartUploadOutput{}, f.call(func() {
		var file []byte
		for _, part := range in.MultipartUpload.Parts {
			file = append(file, f.parts[*part.PartNumber]...)
		}
		f.objects[*in.Key] = file
		f.parts = nil
	})
}

func (f *stoppingS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	object, ok := f.objects[*in.Key]
	if !ok {
		return nil, &types.NoSuchKey{}
	}
	return &s3.GetObjectOutput{ContentLength: aws.Int64(int64(len(object))), Body: io.NopCloser(bytes.NewReader(object))}, nil
}

func (f *stoppingS3) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	object, ok := f.objects[*in.Key]
	if !ok {
		return nil, &types.NotFound{}
	}
	return &s3.HeadObjectOutput{ContentLength: aws.Int64(int64(len(object))), Metadata: f.metadata[*in.Key]}, nil
}

func (f *stoppingS3) ListParts(context.Context, *s3.ListPartsInput, ...func(*s3.Options)) (*s3.ListPartsOutput, error) {
	if f.parts == nil {
		return nil, &types.NoSuchUpload{}
	}
	out := &s3.ListPartsOutput{}
	for number, part := range f.parts {
		out.Parts = append(out.Parts, types.Part{PartNumber: aws.Int32(number), Size: aws.Int64(int64(len(part))), ETag: aws.String("etag")})
	}
	slices.SortFunc(out.Parts, func(a, b types.Part) int { return int(*a.PartNumber - *b.PartNumber) })
	return out, nil
}

// TestIncompletePartIsKept stops tusd at every request that changes something in S3 while an
// upload is resumed several times. Bytes that were acknowledged must never be lost, and the
// upload must be able to continue from the offset that tusd reports.
func TestIncompletePartIsKept(t *testing.T) {
	ctx := context.Background()
	file := []byte("the lamp was lit at dusk")
	// With parts of 5 bytes, these offsets lead to incomplete parts that are created,
	// extended, turned into a part, and replaced by a new incomplete part.
	allOffsets := []int{3, 4, 7, 15, 17, len(file)}

	// run uploads the file and returns whether tusd was stopped on the way.
	// If legacy is true, the first incomplete part was stored by a version of tusd that did not
	// record its part number.
	run := func(t *testing.T, stopAt int, applied, legacy bool) bool {
		f := newStoppingS3()
		store := New("bucket", f)
		store.MinPartSize = 5
		store.PreferredPartSize = 5
		store.SetConcurrentPartUploads(1)

		upload, err := store.NewUpload(ctx, handler.FileInfo{ID: "uploadId", Size: int64(len(file))})
		require.NoError(t, err)
		f.calls, f.stopAt, f.applied = 0, stopAt, applied

		// getOffset is what a HEAD request does.
		getOffset := func() int {
			upload, err = store.GetUpload(ctx, "uploadId+multipartId")
			require.NoError(t, err)
			info, err := upload.GetInfo(ctx)
			require.NoError(t, err)
			return int(info.Offset)
		}

		offsets := allOffsets
		if legacy {
			// Turn the legacy incomplete part directly into a part.
			offsets = []int{3, 7, 15, 17, len(file)}
		}
		acknowledged := 0
		for acknowledged < len(file) {
			next := offsets[slices.IndexFunc(offsets, func(o int) bool { return o > acknowledged })]
			offset := getOffset()
			require.Equal(t, acknowledged, offset, "offset does not match the acknowledged bytes")

			n, err := upload.WriteChunk(ctx, int64(offset), bytes.NewReader(file[offset:next]))
			if err == nil {
				require.Equal(t, next, offset+int(n))
				acknowledged = next
				if legacy && offset == 0 {
					f.metadata["uploadId.part"] = nil
					upload, err = store.GetUpload(ctx, "uploadId+multipartId")
					require.NoError(t, err)
				}
				continue
			}

			require.ErrorIs(t, err, errStopped)
			f.stopAt = 0 // tusd is started again
			offset = getOffset()
			require.GreaterOrEqual(t, offset, acknowledged, "acknowledged bytes are lost")
			require.LessOrEqual(t, offset, next, "bytes are counted twice")
			acknowledged = offset
		}

		if err := upload.FinishUpload(ctx); err != nil {
			require.ErrorIs(t, err, errStopped)
			f.stopAt = 0
			require.Equal(t, len(file), getOffset())
			if f.parts != nil {
				require.NoError(t, upload.FinishUpload(ctx))
			}
		}
		require.Equal(t, string(file), string(f.objects["uploadId"]))
		stopped := stopAt != 0 && f.calls >= stopAt
		if !stopped {
			require.NotContains(t, f.objects, "uploadId.part")
		}
		return stopped
	}

	for _, legacy := range []bool{false, true} {
		require.False(t, run(t, 0, false, legacy))
		finished := false
		for stopAt := 1; !finished; stopAt++ {
			for _, applied := range []bool{false, true} {
				t.Run(fmt.Sprintf("legacy part %t, call %d, applied %t", legacy, stopAt, applied), func(t *testing.T) {
					if !run(t, stopAt, applied, legacy) {
						finished = true // there is no call with this number
					}
				})
			}
		}
	}
}

// TestIncompletePartAfterGap has an upload in which part 3 is missing, because it failed while
// part 4 was uploaded at the same time (#1315). The next part gets the number 4 as well, so an
// existing part 4 does not mean that the bytes of the incomplete part are stored.
func TestIncompletePartAfterGap(t *testing.T) {
	ctx := context.Background()
	f := newStoppingS3()
	store := New("bucket", f)
	store.MinPartSize = 5
	store.PreferredPartSize = 5

	_, err := store.NewUpload(ctx, handler.FileInfo{ID: "uploadId", Size: 40})
	require.NoError(t, err)
	for _, number := range []int32{1, 2, 4} {
		f.parts[number] = []byte("abcde")
	}

	upload, err := store.GetUpload(ctx, "uploadId+multipartId")
	require.NoError(t, err)
	n, err := upload.WriteChunk(ctx, 15, bytes.NewReader([]byte("xyz")))
	require.NoError(t, err)
	require.EqualValues(t, 3, n)

	upload, err = store.GetUpload(ctx, "uploadId+multipartId")
	require.NoError(t, err)
	info, err := upload.GetInfo(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 18, info.Offset, "acknowledged bytes are lost")
}

var errPart = errors.New("part failed")

// failingPartS3 fails every UploadPart while fail is true. All other calls work.
type failingPartS3 struct {
	*stoppingS3
	fail bool
}

func (f *failingPartS3) UploadPart(ctx context.Context, in *s3.UploadPartInput, opts ...func(*s3.Options)) (*s3.UploadPartOutput, error) {
	if f.fail {
		return nil, errPart
	}
	return f.stoppingS3.UploadPart(ctx, in, opts...)
}

// TestIncompletePartAfterFailedPart has a part that fails while tusd keeps running.
func TestIncompletePartAfterFailedPart(t *testing.T) {
	ctx := context.Background()
	for name, next := range map[string]string{
		"only a part":                   "de",   // "abcde"
		"a part and an incomplete part": "defg", // "abcde", "fg"
	} {
		t.Run(name, func(t *testing.T) {
			f := &failingPartS3{stoppingS3: newStoppingS3()}
			store := New("bucket", f)
			store.MinPartSize = 5
			store.PreferredPartSize = 5

			upload, err := store.NewUpload(ctx, handler.FileInfo{ID: "uploadId", Size: 40})
			require.NoError(t, err)
			_, err = upload.WriteChunk(ctx, 0, bytes.NewReader([]byte("abc")))
			require.NoError(t, err)

			f.fail = true
			upload, err = store.GetUpload(ctx, "uploadId+multipartId")
			require.NoError(t, err)
			_, err = upload.WriteChunk(ctx, 3, bytes.NewReader([]byte(next)))
			require.ErrorIs(t, err, errPart)
			require.Equal(t, "abc", string(f.objects["uploadId.part"]), "acknowledged bytes are lost")

			// Once the part is stored, the old incomplete part is removed or replaced.
			f.fail = false
			upload, err = store.GetUpload(ctx, "uploadId+multipartId")
			require.NoError(t, err)
			_, err = upload.WriteChunk(ctx, 3, bytes.NewReader([]byte(next)))
			require.NoError(t, err)
			if rest := next[2:]; rest == "" {
				require.NotContains(t, f.objects, "uploadId.part")
			} else {
				require.Equal(t, rest, string(f.objects["uploadId.part"]))
			}
		})
	}
}

// TestFinishUploadAfterFailedPart has a request without a body that declares the length. The
// handler calls FinishUpload even if WriteChunk failed to turn the incomplete part into a part.
func TestFinishUploadAfterFailedPart(t *testing.T) {
	ctx := context.Background()
	f := &failingPartS3{stoppingS3: newStoppingS3()}
	store := New("bucket", f)
	store.MinPartSize = 5
	store.PreferredPartSize = 5

	upload, err := store.NewUpload(ctx, handler.FileInfo{ID: "uploadId", SizeIsDeferred: true})
	require.NoError(t, err)
	_, err = upload.WriteChunk(ctx, 0, bytes.NewReader([]byte("abc")))
	require.NoError(t, err)
	require.NoError(t, store.AsLengthDeclarableUpload(upload).DeclareLength(ctx, 3))

	f.fail = true
	_, err = upload.WriteChunk(ctx, 3, bytes.NewReader(nil))
	require.ErrorIs(t, err, errPart)
	require.ErrorContains(t, upload.FinishUpload(ctx), "part 1 was not stored")

	f.fail = false
	upload, err = store.GetUpload(ctx, "uploadId+multipartId")
	require.NoError(t, err)
	info, err := upload.GetInfo(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 3, info.Offset, "acknowledged bytes are lost")
	require.NoError(t, upload.FinishUpload(ctx))
	require.Equal(t, "abc", string(f.objects["uploadId"]))
}

// TestFinishUploadStopped stops tusd at every write while FinishUpload turns the incomplete
// part into the last part.
func TestFinishUploadStopped(t *testing.T) {
	ctx := context.Background()
	// The writes are UploadPart, CompleteMultipartUpload and DeleteObject.
	for stopAt := 1; stopAt <= 3; stopAt++ {
		for _, applied := range []bool{false, true} {
			t.Run(fmt.Sprintf("call %d, applied %t", stopAt, applied), func(t *testing.T) {
				f := newStoppingS3()
				store := New("bucket", f)
				store.MinPartSize = 5
				store.PreferredPartSize = 5

				upload, err := store.NewUpload(ctx, handler.FileInfo{ID: "uploadId", SizeIsDeferred: true})
				require.NoError(t, err)
				_, err = upload.WriteChunk(ctx, 0, bytes.NewReader([]byte("abc")))
				require.NoError(t, err)
				require.NoError(t, store.AsLengthDeclarableUpload(upload).DeclareLength(ctx, 3))

				f.calls, f.stopAt, f.applied = 0, stopAt, applied
				err = upload.FinishUpload(ctx)
				if stopAt == 3 {
					require.NoError(t, err, "a failed delete must not fail a complete upload")
				} else {
					require.ErrorIs(t, err, errStopped)
				}

				f.stopAt = 0
				upload, err = store.GetUpload(ctx, "uploadId+multipartId")
				require.NoError(t, err)
				info, err := upload.GetInfo(ctx)
				require.NoError(t, err)
				require.EqualValues(t, 3, info.Offset)
				if f.parts != nil {
					require.NoError(t, upload.FinishUpload(ctx))
				}
				require.Equal(t, "abc", string(f.objects["uploadId"]))
			})
		}
	}
}

// TestIncompletePartWithLowerPartSize lowers the part size while an incomplete part exists, and
// stops tusd after the first part.
func TestIncompletePartWithLowerPartSize(t *testing.T) {
	ctx := context.Background()
	f := newStoppingS3()
	store := New("bucket", f)
	store.MinPartSize = 5
	store.PreferredPartSize = 5
	store.SetConcurrentPartUploads(1)

	upload, err := store.NewUpload(ctx, handler.FileInfo{ID: "uploadId", Size: 40})
	require.NoError(t, err)
	_, err = upload.WriteChunk(ctx, 0, bytes.NewReader([]byte("abcd")))
	require.NoError(t, err)

	store.MinPartSize = 2
	store.PreferredPartSize = 2
	f.calls, f.stopAt, f.applied = 0, 1, true
	upload, err = store.GetUpload(ctx, "uploadId+multipartId")
	require.NoError(t, err)
	_, err = upload.WriteChunk(ctx, 4, bytes.NewReader([]byte("efgh")))
	require.ErrorIs(t, err, errStopped)

	upload, err = store.GetUpload(ctx, "uploadId+multipartId")
	require.NoError(t, err)
	info, err := upload.GetInfo(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 4, info.Offset, "acknowledged bytes are lost")
}
