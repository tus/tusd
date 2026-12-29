package handler_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"

	. "github.com/tus/tusd/v2/pkg/handler"
)

func TestPatch(t *testing.T) {
	SubTest(t, "UploadChunk", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload := NewMockFullUpload(ctrl)

		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				ID:     "yes",
				Offset: 5,
				Size:   10,
			}, nil),
			upload.EXPECT().WriteChunk(gomock.Any(), int64(5), NewReaderMatcher("hello")).Return(int64(5), nil),
			upload.EXPECT().FinishUpload(gomock.Any()),
		)

		handler, _ := NewHandler(Config{
			StoreComposer:         composer,
			NotifyCompleteUploads: true,
		})

		c := make(chan HookEvent, 1)
		handler.CompleteUploads = c

		(&httpTest{
			Method: "PATCH",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "5",
			},
			ReqBody: strings.NewReader("hello"),
			Code:    http.StatusNoContent,
			ResHeader: map[string]string{
				"Upload-Offset": "10",
			},
		}).Run(handler, t)

		a := assert.New(t)
		event := <-c
		info := event.Upload
		a.Equal("yes", info.ID)
		a.EqualValues(int64(10), info.Size)
		a.Equal(int64(10), info.Offset)

		req := event.HTTPRequest
		a.Equal("PATCH", req.Method)
		a.Equal("yes", req.URI)
		a.Equal("5", req.Header.Get("Upload-Offset"))
	})

	SubTest(t, "MethodOverriding", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload := NewMockFullUpload(ctrl)

		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				ID:     "yes",
				Offset: 5,
				Size:   10,
			}, nil),
			upload.EXPECT().WriteChunk(gomock.Any(), int64(5), NewReaderMatcher("hello")).Return(int64(5), nil),
			upload.EXPECT().FinishUpload(gomock.Any()),
		)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		(&httpTest{
			Method: "POST",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable":          "1.0.0",
				"Upload-Offset":          "5",
				"Content-Type":           "application/offset+octet-stream",
				"X-HTTP-Method-Override": "PATCH",
			},
			ReqBody: strings.NewReader("hello"),
			Code:    http.StatusNoContent,
			ResHeader: map[string]string{
				"Upload-Offset": "10",
			},
		}).Run(handler, t)
	})

	SubTest(t, "UploadChunkToFinished", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload := NewMockFullUpload(ctrl)

		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				ID:     "yes",
				Offset: 20,
				Size:   20,
			}, nil),
		)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		(&httpTest{
			Method: "PATCH",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "20",
			},
			ReqBody: strings.NewReader(""),
			Code:    http.StatusNoContent,
			ResHeader: map[string]string{
				"Upload-Offset": "20",
			},
		}).Run(handler, t)
	})

	SubTest(t, "UploadNotFoundFail", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		// We wrap the error test whether the handler correctly unwraps it again
		// to get an handler.Error.
		err := fmt.Errorf("extra info: %w", ErrNotFound)

		store.EXPECT().GetUpload(gomock.Any(), "no").Return(nil, err)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		(&httpTest{
			Method: "PATCH",
			URL:    "no",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "5",
			},
			Code: http.StatusNotFound,
		}).Run(handler, t)
	})

	SubTest(t, "MissmatchingOffsetFail", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload := NewMockFullUpload(ctrl)

		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				ID:     "yes",
				Offset: 5,
			}, nil),
		)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		(&httpTest{
			Method: "PATCH",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "4",
			},
			Code:    http.StatusConflict,
			ResBody: "ERR_MISMATCHED_OFFSET: mismatched offset\n",
			ResHeader: map[string]string{
				"Upload-Offset": "5",
			},
		}).Run(handler, t)
		assert.NotContains(t, ErrMismatchOffset.HTTPResponse.Header, "Upload-Offset")
	})

	SubTest(t, "ExceedingMaxSizeFail", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload := NewMockFullUpload(ctrl)

		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				ID:     "yes",
				Offset: 5,
				Size:   10,
			}, nil),
		)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		(&httpTest{
			Method: "PATCH",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "5",
			},
			ReqBody: strings.NewReader("hellothisismorethan15bytes"),
			Code:    http.StatusRequestEntityTooLarge,
		}).Run(handler, t)
	})

	SubTest(t, "InvalidContentTypeFail", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		(&httpTest{
			Method: "PATCH",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/fail",
				"Upload-Offset": "5",
			},
			ReqBody: strings.NewReader("hellothisismorethan15bytes"),
			Code:    http.StatusBadRequest,
		}).Run(handler, t)
	})

	SubTest(t, "InvalidOffsetFail", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		(&httpTest{
			Method: "PATCH",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "-5",
			},
			ReqBody: strings.NewReader("hellothisismorethan15bytes"),
			Code:    http.StatusBadRequest,
		}).Run(handler, t)
	})

	SubTest(t, "OverflowWithoutLength", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		// In this test we attempt to upload more than 15 bytes to an upload
		// which has only space for 15 bytes (offset of 5 and size of 20).
		// The request does not contain the Content-Length header and the handler
		// therefore does not know the chunk's size before. The wanted behavior
		// is that even if the uploader supplies more than 15 bytes, we only
		// pass 15 bytes to the data store and ignore the rest.

		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload := NewMockFullUpload(ctrl)

		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				ID:     "yes",
				Offset: 5,
				Size:   20,
			}, nil),
			upload.EXPECT().WriteChunk(gomock.Any(), int64(5), NewReaderMatcher("hellothisismore")).Return(int64(15), nil),
			upload.EXPECT().FinishUpload(gomock.Any()),
		)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		// Wrap the string.Reader in a NopCloser to hide its type. else
		// http.NewRequest() will detect the we supply a strings.Reader as body
		// and use this information to set the Content-Length header which we
		// explicitly do not want (see comment above for reason).
		body := io.NopCloser(strings.NewReader("hellothisismorethan15bytes"))

		(&httpTest{
			Method: "PATCH",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "5",
			},
			ReqBody: body,
			Code:    http.StatusRequestEntityTooLarge,
			ResBody: "ERR_UPLOAD_SIZE_EXCEEDED: upload's size exceeded\n",
		}).Run(handler, t)
	})

	SubTest(t, "DeferredLengthExceedingMaxSizeWithContentLength", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		// Regression test for #1032: when Upload-Defer-Length is used, a PATCH with
		// Content-Length must still respect MaxSize. Previously the Content-Length
		// unconditionally overrode the MaxSize clamp, allowing oversized uploads.
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload := NewMockFullUpload(ctrl)

		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				ID:             "yes",
				Offset:         5,
				Size:           0,
				SizeIsDeferred: true,
			}, nil),
			upload.EXPECT().WriteChunk(gomock.Any(), int64(5), NewReaderMatcher("hellothisismore")).Return(int64(15), nil),
		)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
			MaxSize:       20,
		})

		(&httpTest{
			Method: "PATCH",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "5",
			},
			ReqBody: strings.NewReader("hellothisismorethan15bytes"),
			Code:    http.StatusRequestEntityTooLarge,
			ResBody: "ERR_UPLOAD_SIZE_EXCEEDED: upload's size exceeded\n",
		}).Run(handler, t)
	})

	SubTest(t, "DeclareLengthOnFinalChunk", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload := NewMockFullUpload(ctrl)

		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				ID:             "yes",
				Offset:         5,
				Size:           0,
				SizeIsDeferred: true,
			}, nil),
			store.EXPECT().AsLengthDeclarableUpload(upload).Return(upload),
			upload.EXPECT().DeclareLength(gomock.Any(), int64(20)),
			upload.EXPECT().WriteChunk(gomock.Any(), int64(5), NewReaderMatcher("hellothisismore")).Return(int64(15), nil),
			upload.EXPECT().FinishUpload(gomock.Any()),
		)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
			MaxSize:       20,
		})

		body := strings.NewReader("hellothisismore")

		(&httpTest{
			Method: "PATCH",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "5",
				"Upload-Length": "20",
			},
			ReqBody: body,
			Code:    http.StatusNoContent,
			ResHeader: map[string]string{
				"Upload-Offset": "20",
			},
		}).Run(handler, t)
	})

	SubTest(t, "DeclareLengthAfterFinalChunk", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload := NewMockFullUpload(ctrl)

		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				ID:             "yes",
				Offset:         20,
				Size:           0,
				SizeIsDeferred: true,
			}, nil),
			store.EXPECT().AsLengthDeclarableUpload(upload).Return(upload),
			upload.EXPECT().DeclareLength(gomock.Any(), int64(20)),
			upload.EXPECT().FinishUpload(gomock.Any()),
		)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
			MaxSize:       20,
		})

		(&httpTest{
			Method: "PATCH",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "20",
				"Upload-Length": "20",
			},
			ReqBody:   nil,
			Code:      http.StatusNoContent,
			ResHeader: map[string]string{},
		}).Run(handler, t)
	})

	// Real requests have a body even if it is empty, so stores are asked to write nothing.
	SubTest(t, "DeclareLengthWithEmptyBody", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload := NewMockFullUpload(ctrl)

		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				ID:             "yes",
				Offset:         20,
				Size:           0,
				SizeIsDeferred: true,
			}, nil),
			store.EXPECT().AsLengthDeclarableUpload(upload).Return(upload),
			upload.EXPECT().DeclareLength(gomock.Any(), int64(20)),
			upload.EXPECT().WriteChunk(gomock.Any(), int64(20), NewReaderMatcher("")).Return(int64(0), nil),
			upload.EXPECT().FinishUpload(gomock.Any()),
		)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
			MaxSize:       20,
		})

		(&httpTest{
			Method: "PATCH",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "20",
				"Upload-Length": "20",
			},
			ReqBody:   http.NoBody,
			Code:      http.StatusNoContent,
			ResHeader: map[string]string{},
		}).Run(handler, t)
	})

	SubTest(t, "DeclareLengthOnNonFinalChunk", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload1 := NewMockFullUpload(ctrl)
		upload2 := NewMockFullUpload(ctrl)

		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload1, nil),
			upload1.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				ID:             "yes",
				Offset:         5,
				Size:           0,
				SizeIsDeferred: true,
			}, nil),
			store.EXPECT().AsLengthDeclarableUpload(upload1).Return(upload1),
			upload1.EXPECT().DeclareLength(gomock.Any(), int64(20)),
			upload1.EXPECT().WriteChunk(gomock.Any(), int64(5), NewReaderMatcher("hello")).Return(int64(5), nil),

			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload2, nil),
			upload2.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				ID:             "yes",
				Offset:         10,
				Size:           20,
				SizeIsDeferred: false,
			}, nil),
			upload2.EXPECT().WriteChunk(gomock.Any(), int64(10), NewReaderMatcher("thisismore")).Return(int64(10), nil),
			upload2.EXPECT().FinishUpload(gomock.Any()),
		)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
			MaxSize:       20,
		})

		(&httpTest{
			Method: "PATCH",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "5",
				"Upload-Length": "20",
			},
			ReqBody: strings.NewReader("hello"),
			Code:    http.StatusNoContent,
			ResHeader: map[string]string{
				"Upload-Offset": "10",
			},
		}).Run(handler, t)

		(&httpTest{
			Method: "PATCH",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "10",
			},
			ReqBody: strings.NewReader("thisismore"),
			Code:    http.StatusNoContent,
			ResHeader: map[string]string{
				"Upload-Offset": "20",
			},
		}).Run(handler, t)
	})

	SubTest(t, "Locker", func(t *testing.T, store *MockFullDataStore, _ *StoreComposer) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		locker := NewMockFullLocker(ctrl)
		lock := NewMockFullLock(ctrl)
		upload := NewMockFullUpload(ctrl)

		gomock.InOrder(
			locker.EXPECT().NewLock("yes").Return(lock, nil),
			lock.EXPECT().Lock(gomock.Any(), gomock.Any()).Return(nil),
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				ID:     "yes",
				Offset: 0,
				Size:   20,
			}, nil),
			upload.EXPECT().WriteChunk(gomock.Any(), int64(0), NewReaderMatcher("hello")).Return(int64(5), nil),
			lock.EXPECT().Unlock().Return(nil),
		)

		composer := NewStoreComposer()
		composer.UseCore(store)
		composer.UseLocker(locker)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		(&httpTest{
			Method: "PATCH",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "0",
			},
			ReqBody: strings.NewReader("hello"),
			Code:    http.StatusNoContent,
		}).Run(handler, t)
	})

	SubTest(t, "RequestUnlock", func(t *testing.T, store *MockFullDataStore, _ *StoreComposer) {
		// This test ensures that the handler will stop an onging write if another request wants the lock.
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		locker := NewMockFullLocker(ctrl)
		lock := NewMockFullLock(ctrl)
		upload := NewMockFullUpload(ctrl)

		var requestReleaseFn func()

		// Mock a typical data store. The lock's requestRelease function is exposed, so we can
		// later call it. The WriteChunk mock simulates a real store, which waits until the source is closed
		// instead of returning immediately.
		gomock.InOrder(
			locker.EXPECT().NewLock("yes").Return(lock, nil),
			lock.EXPECT().Lock(gomock.Any(), gomock.Any()).Do(func(_ context.Context, requestRelease func()) {
				requestReleaseFn = requestRelease
			}).Return(nil),
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				ID:     "yes",
				Offset: 0,
				Size:   20,
			}, nil),
			upload.EXPECT().WriteChunk(gomock.Any(), int64(0), gomock.Any()).DoAndReturn(func(_ context.Context, _ int64, src io.Reader) (int64, error) {
				data, err := io.ReadAll(src)
				if string(data) != "hello" {
					panic("unexpected result of reading source")
				}
				return int64(len(data)), err
			}),
			lock.EXPECT().Unlock().Return(nil),
		)

		composer := NewStoreComposer()
		composer.UseCore(store)
		composer.UseLocker(locker)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		// Simulate an ongoing upload. The write must happen in a goroutine because
		// io.PipeWriter.Write will block until a read operation occurs.
		// After the write, we simulate that another request wants to acquire the lock.
		reader, writer := io.Pipe()
		go func() {
			writer.Write([]byte("hello"))
			requestReleaseFn()
		}()

		(&httpTest{
			Method: "PATCH",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "0",
			},
			ReqBody: reader,
			Code:    http.StatusBadRequest,
			ResBody: "ERR_UPLOAD_INTERRUPTED: upload has been interrupted by another request for this upload resource\n",
		}).Run(handler, t)
	})

	SubTest(t, "NotifyUploadProgress", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload := NewMockFullUpload(ctrl)

		// We simulate that the upload has already an offset of 10 bytes. Therefore, the progress notifications
		// must be the sum of the exisiting offset and the newly read bytes.
		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				ID:     "yes",
				Offset: 10,
				Size:   100,
			}, nil),
			upload.EXPECT().WriteChunk(gomock.Any(), int64(10), NewReaderMatcher("first second third")).Return(int64(18), nil),
		)

		handler, _ := NewHandler(Config{
			StoreComposer:        composer,
			NotifyUploadProgress: true,
		})

		c := make(chan HookEvent)
		handler.UploadProgress = c

		reader, writer := io.Pipe()
		a := assert.New(t)

		go func() {
			writer.Write([]byte("first "))
			event := <-c

			info := event.Upload
			a.Equal("yes", info.ID)
			a.Equal(int64(100), info.Size)
			a.Equal(int64(16), info.Offset)

			writer.Write([]byte("second "))
			writer.Write([]byte("third"))

			event = <-c
			info = event.Upload
			a.Equal("yes", info.ID)
			a.Equal(int64(100), info.Size)
			a.Equal(int64(28), info.Offset)

			writer.Close()

			// No progress event is sent after the writer is closed
			// because an event for 18 bytes was already emitted.
		}()

		(&httpTest{
			Method: "PATCH",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "10",
			},
			ReqBody: reader,
			Code:    http.StatusNoContent,
			ResHeader: map[string]string{
				"Upload-Offset": "28",
			},
		}).Run(handler, t)

		// Wait a short time after the request has been handled before closing the
		// channel because another goroutine may still write to the channel.
		<-time.After(10 * time.Millisecond)
		close(handler.UploadProgress)

		_, more := <-c
		a.False(more)
	})

	SubTest(t, "NotifyUploadProgressAfterRequestEnd", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		// The last progress event is emitted once the request has ended. Its context must still
		// be usable, otherwise hooks like post-receive fail before they are sent.
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload := NewMockFullUpload(ctrl)

		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				ID:     "yes",
				Offset: 0,
				Size:   100,
			}, nil),
			upload.EXPECT().WriteChunk(gomock.Any(), int64(0), NewReaderMatcher("first ")).Return(int64(6), nil),
		)

		handler, _ := NewHandler(Config{
			StoreComposer:        composer,
			NotifyUploadProgress: true,
			// Longer than the request, so only the final event is emitted.
			UploadProgressInterval:           time.Hour,
			GracefulRequestCompletionTimeout: time.Millisecond,
		})

		c := make(chan HookEvent)
		handler.UploadProgress = c

		reader, writer := io.Pipe()
		a := assert.New(t)

		go func() {
			writer.Write([]byte("first "))
			writer.Close()
		}()

		requestCtx, endRequest := context.WithCancel(context.Background())
		(&httpTest{
			Context: requestCtx,
			Method:  "PATCH",
			URL:     "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "0",
			},
			ReqBody: reader,
			Code:    http.StatusNoContent,
		}).Run(handler, t)
		// net/http cancels the request context once ServeHTTP returns.
		endRequest()

		select {
		case event := <-c:
			a.Equal(int64(6), event.Upload.Offset)
			a.NoError(event.Context.Err())
		case <-time.After(time.Second):
			t.Fatal("no progress event after the request ended")
		}

		close(handler.UploadProgress)
	})

	SubTest(t, "StopUpload", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload := NewMockFullUpload(ctrl)

		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				ID:     "yes",
				Offset: 0,
				Size:   100,
			}, nil),
			upload.EXPECT().WriteChunk(gomock.Any(), int64(0), NewReaderMatcher("first ")).Return(int64(6), nil),
			store.EXPECT().AsTerminatableUpload(upload).Return(upload),
			upload.EXPECT().Terminate(gomock.Any()),
		)

		handler, _ := NewHandler(Config{
			StoreComposer:        composer,
			NotifyUploadProgress: true,
		})

		c := make(chan HookEvent)
		handler.UploadProgress = c

		reader, writer := io.Pipe()
		a := assert.New(t)

		go func() {
			writer.Write([]byte("first "))

			event := <-c
			info := event.Upload
			// Include a custom response
			info.StopUpload(HTTPResponse{
				StatusCode: http.StatusPaymentRequired,
				Body:       "upload is stopped because you didn't pay",
				Header: HTTPHeader{
					"X-Foo": "bar",
				},
			})

			// Wait a short time to ensure that the goroutine in the PATCH
			// handler has received and processed the stop event.
			<-time.After(10 * time.Millisecond)

			// Assert that the "request body" has been closed.
			_, err := writer.Write([]byte("second "))
			a.Equal(err, io.ErrClosedPipe)

			// Close the upload progress handler so that the main goroutine
			// can exit properly after waiting for this goroutine to finish.
			close(handler.UploadProgress)
		}()

		(&httpTest{
			Method: "PATCH",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "0",
			},
			ReqBody: reader,
			Code:    http.StatusPaymentRequired,
			ResHeader: map[string]string{
				"Upload-Offset": "",
				"X-Foo":         "bar",
			},
			ResBody: "upload is stopped because you didn't pay",
		}).Run(handler, t)

		_, more := <-c
		a.False(more)
	})

	SubTest(t, "BodyReadError", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		// This test ensure that error that occurr from reading the request body are not forwarded to the
		// storage backend but are still causing an
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload := NewMockFullUpload(ctrl)

		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				ID:     "yes",
				Offset: 0,
				Size:   100,
			}, nil),
			// The reader for WriteChunk must not return an error.
			upload.EXPECT().WriteChunk(gomock.Any(), int64(0), NewReaderMatcher("first ")).Return(int64(6), nil),
		)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		reader, writer := io.Pipe()
		a := assert.New(t)

		go func() {
			writer.Write([]byte("first "))
			err := writer.CloseWithError(errors.New("an error while reading the body"))
			a.NoError(err)
		}()

		(&httpTest{
			Method: "PATCH",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "0",
			},
			ReqBody: reader,
			Code:    http.StatusInternalServerError,
			ResHeader: map[string]string{
				"Upload-Offset": "",
			},
			ResBody: "ERR_INTERNAL_SERVER_ERROR: an error while reading the body\n",
		}).Run(handler, t)
	})

	SubTest(t, "InterruptRequestHandling", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload := NewMockFullUpload(ctrl)

		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				ID:     "yes",
				Offset: 0,
				Size:   100,
			}, nil),
			upload.EXPECT().WriteChunk(gomock.Any(), int64(0), NewReaderMatcher("first ")).Return(int64(6), nil),
		)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		reader, writer := io.Pipe()
		a := assert.New(t)

		ctx, cancel := context.WithCancelCause(context.Background())

		go func() {
			writer.Write([]byte("first "))

			cancel(ErrServerShutdown)

			// Wait a short time to ensure that the goroutine in the PATCH
			// handler has received and processed the stop event.
			<-time.After(10 * time.Millisecond)

			// Assert that the "request body" has been closed.
			_, err := writer.Write([]byte("second "))
			a.Equal(err, io.ErrClosedPipe)
		}()

		(&httpTest{
			Context: ctx,
			Method:  "PATCH",
			URL:     "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "0",
			},
			ReqBody: reader,
			Code:    http.StatusServiceUnavailable,
			ResHeader: map[string]string{
				"Upload-Offset": "",
			},
			ResBody: "ERR_SERVER_SHUTDOWN: request has been interrupted because the server is shutting down\n",
		}).Run(handler, t)
	})

	SubTest(t, "InterruptConcurrentlyWithBodySetUp", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		// The request is interrupted from another goroutine while the handler sets up the
		// request body. Nothing orders the two, so this reports a data race under -race if
		// the body is not handed over to the context safely. Whichever side runs first, the
		// body must be closed and the interruption reported.
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload := NewMockFullUpload(ctrl)

		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)

		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).DoAndReturn(func(context.Context) (FileInfo, error) {
				go cancel(ErrServerShutdown)
				return FileInfo{ID: "yes", Offset: 0, Size: 100}, nil
			}),
			// The client never sends data, so reading only ends once the body is closed.
			upload.EXPECT().WriteChunk(gomock.Any(), int64(0), NewReaderMatcher("")).Return(int64(0), nil),
		)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		reader, writer := io.Pipe()
		defer writer.Close()

		(&httpTest{
			Context: ctx,
			Method:  "PATCH",
			URL:     "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
				"Content-Type":  "application/offset+octet-stream",
				"Upload-Offset": "0",
			},
			ReqBody: reader,
			Code:    http.StatusServiceUnavailable,
			ResBody: "ERR_SERVER_SHUTDOWN: request has been interrupted because the server is shutting down\n",
		}).Run(handler, t)
	})

	SubTest(t, "InterruptBeforeBodySetUp", func(t *testing.T, _ *MockFullDataStore, _ *StoreComposer) {
		// The request is interrupted while the upload info is fetched, before the handler
		// has set up the request body. synctest.Wait ensures that the context's goroutine
		// has already seen the interruption (and no body) when the body is set up, so the
		// interruption must be picked up there instead of being lost.
		synctest.Test(t, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			// Let the delayed request context run out, so its goroutine exits before the
			// bubble ends. This is deferred so it also happens if the test fails early.
			defer time.Sleep(2 * time.Second)
			store := NewMockFullDataStore(ctrl)
			upload := NewMockFullUpload(ctrl)

			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)

			gomock.InOrder(
				store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
				upload.EXPECT().GetInfo(gomock.Any()).DoAndReturn(func(context.Context) (FileInfo, error) {
					cancel(ErrServerShutdown)
					synctest.Wait()
					return FileInfo{ID: "yes", Offset: 0, Size: 100}, nil
				}),
				// The body holds data, which must not be read after the interruption.
				upload.EXPECT().WriteChunk(gomock.Any(), int64(0), gomock.Any()).DoAndReturn(func(_ context.Context, _ int64, src io.Reader) (int64, error) {
					data, err := io.ReadAll(src)
					if len(data) != 0 {
						t.Errorf("read %d bytes after the request was interrupted", len(data))
					}
					return int64(len(data)), err
				}),
			)

			composer := NewStoreComposer()
			composer.UseCore(store)

			handler, _ := NewHandler(Config{
				StoreComposer:                    composer,
				GracefulRequestCompletionTimeout: time.Second,
			})

			(&httpTest{
				Context: ctx,
				Method:  "PATCH",
				URL:     "yes",
				ReqHeader: map[string]string{
					"Tus-Resumable": "1.0.0",
					"Content-Type":  "application/offset+octet-stream",
					"Upload-Offset": "0",
				},
				ReqBody: strings.NewReader("hello"),
				Code:    http.StatusServiceUnavailable,
				ResBody: "ERR_SERVER_SHUTDOWN: request has been interrupted because the server is shutting down\n",
			}).Run(handler, t)
		})
	})

	SubTest(t, "RequestUnlockBeforeBodySetUp", func(t *testing.T, _ *MockFullDataStore, _ *StoreComposer) {
		// Another request asks for the lock while the upload info is fetched, before the
		// handler has set up the request body. The handler must still stop and release
		// the lock instead of reading the whole body first.
		synctest.Test(t, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			// Let the delayed request context run out, so its goroutine exits before the
			// bubble ends. This is deferred so it also happens if the test fails early.
			defer time.Sleep(2 * time.Second)
			store := NewMockFullDataStore(ctrl)
			locker := NewMockFullLocker(ctrl)
			lock := NewMockFullLock(ctrl)
			upload := NewMockFullUpload(ctrl)

			var requestReleaseFn func()

			gomock.InOrder(
				locker.EXPECT().NewLock("yes").Return(lock, nil),
				lock.EXPECT().Lock(gomock.Any(), gomock.Any()).Do(func(_ context.Context, requestRelease func()) {
					requestReleaseFn = requestRelease
				}).Return(nil),
				store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
				upload.EXPECT().GetInfo(gomock.Any()).DoAndReturn(func(context.Context) (FileInfo, error) {
					requestReleaseFn()
					synctest.Wait()
					return FileInfo{ID: "yes", Offset: 0, Size: 100}, nil
				}),
				upload.EXPECT().WriteChunk(gomock.Any(), int64(0), gomock.Any()).DoAndReturn(func(_ context.Context, _ int64, src io.Reader) (int64, error) {
					data, err := io.ReadAll(src)
					if len(data) != 0 {
						t.Errorf("read %d bytes after the request was interrupted", len(data))
					}
					return int64(len(data)), err
				}),
				lock.EXPECT().Unlock().Return(nil),
			)

			composer := NewStoreComposer()
			composer.UseCore(store)
			composer.UseLocker(locker)

			handler, _ := NewHandler(Config{
				StoreComposer:                    composer,
				GracefulRequestCompletionTimeout: time.Second,
			})

			(&httpTest{
				Method: "PATCH",
				URL:    "yes",
				ReqHeader: map[string]string{
					"Tus-Resumable": "1.0.0",
					"Content-Type":  "application/offset+octet-stream",
					"Upload-Offset": "0",
				},
				ReqBody: strings.NewReader("hello"),
				Code:    http.StatusBadRequest,
				ResBody: "ERR_UPLOAD_INTERRUPTED: upload has been interrupted by another request for this upload resource\n",
			}).Run(handler, t)
		})
	})

	SubTest(t, "ExperimentalProtocol", func(t *testing.T, _ *MockFullDataStore, _ *StoreComposer) {
		for _, interopVersion := range []string{"3", "4", "5", "6"} {
			SubTest(t, "InteropVersion"+interopVersion, func(t *testing.T, _ *MockFullDataStore, _ *StoreComposer) {
				SubTest(t, "CompleteUploadWithKnownSize", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
					ctrl := gomock.NewController(t)
					defer ctrl.Finish()
					upload := NewMockFullUpload(ctrl)

					gomock.InOrder(
						store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
						upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
							ID:             "yes",
							Offset:         5,
							Size:           10,
							SizeIsDeferred: false,
						}, nil),
						upload.EXPECT().WriteChunk(gomock.Any(), int64(5), NewReaderMatcher("hello")).Return(int64(5), nil),
						upload.EXPECT().FinishUpload(gomock.Any()),
					)

					handler, _ := NewHandler(Config{
						StoreComposer:              composer,
						EnableExperimentalProtocol: true,
					})

					(&httpTest{
						Method: "PATCH",
						URL:    "yes",
						ReqHeader: addIETFContentTypeHeader(addIETFUploadCompleteHeader(map[string]string{
							"Upload-Draft-Interop-Version": interopVersion,
							"Upload-Offset":                "5",
						}, true, interopVersion), interopVersion),
						ReqBody: strings.NewReader("hello"),
						Code:    http.StatusNoContent,
						ResHeader: map[string]string{
							"Upload-Offset": "10",
						},
					}).Run(handler, t)
				})
				SubTest(t, "CompleteUploadWithUnknownSize", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
					ctrl := gomock.NewController(t)
					defer ctrl.Finish()
					upload := NewMockFullUpload(ctrl)

					gomock.InOrder(
						store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
						upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
							ID:             "yes",
							Offset:         5,
							Size:           0,
							SizeIsDeferred: true,
						}, nil),
						upload.EXPECT().WriteChunk(gomock.Any(), int64(5), NewReaderMatcher("hello")).Return(int64(5), nil),
						upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
							ID:             "yes",
							Offset:         10,
							Size:           0,
							SizeIsDeferred: true,
						}, nil),
						store.EXPECT().AsLengthDeclarableUpload(upload).Return(upload),
						upload.EXPECT().DeclareLength(gomock.Any(), int64(10)),
						upload.EXPECT().FinishUpload(gomock.Any()),
					)

					handler, _ := NewHandler(Config{
						StoreComposer:              composer,
						EnableExperimentalProtocol: true,
					})

					(&httpTest{
						Method: "PATCH",
						URL:    "yes",
						ReqHeader: addIETFContentTypeHeader(addIETFUploadCompleteHeader(map[string]string{
							"Upload-Draft-Interop-Version": interopVersion,
							"Upload-Offset":                "5",
						}, true, interopVersion), interopVersion),
						ReqBody: strings.NewReader("hello"),
						Code:    http.StatusNoContent,
						ResHeader: map[string]string{
							"Upload-Offset": "10",
						},
					}).Run(handler, t)
				})
				SubTest(t, "ContinueUploadWithKnownSize", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
					ctrl := gomock.NewController(t)
					defer ctrl.Finish()
					upload := NewMockFullUpload(ctrl)

					gomock.InOrder(
						store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
						upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
							ID:             "yes",
							Offset:         5,
							Size:           10,
							SizeIsDeferred: false,
						}, nil),
						upload.EXPECT().WriteChunk(gomock.Any(), int64(5), NewReaderMatcher("hel")).Return(int64(3), nil),
					)

					handler, _ := NewHandler(Config{
						StoreComposer:              composer,
						EnableExperimentalProtocol: true,
					})

					(&httpTest{
						Method: "PATCH",
						URL:    "yes",
						ReqHeader: addIETFContentTypeHeader(addIETFUploadCompleteHeader(map[string]string{
							"Upload-Draft-Interop-Version": interopVersion,
							"Upload-Offset":                "5",
						}, false, interopVersion), interopVersion),
						ReqBody: strings.NewReader("hel"),
						Code:    http.StatusNoContent,
						ResHeader: map[string]string{
							"Upload-Offset": "8",
						},
					}).Run(handler, t)
				})
				SubTest(t, "ContinueUploadWithUnknownSize", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
					ctrl := gomock.NewController(t)
					defer ctrl.Finish()
					upload := NewMockFullUpload(ctrl)

					gomock.InOrder(
						store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
						upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
							ID:             "yes",
							Offset:         5,
							Size:           0,
							SizeIsDeferred: true,
						}, nil),
						upload.EXPECT().WriteChunk(gomock.Any(), int64(5), NewReaderMatcher("hel")).Return(int64(3), nil),
					)

					handler, _ := NewHandler(Config{
						StoreComposer:              composer,
						EnableExperimentalProtocol: true,
					})

					(&httpTest{
						Method: "PATCH",
						URL:    "yes",
						ReqHeader: addIETFContentTypeHeader(addIETFUploadCompleteHeader(map[string]string{
							"Upload-Draft-Interop-Version": interopVersion,
							"Upload-Offset":                "5",
						}, false, interopVersion), interopVersion),
						ReqBody: strings.NewReader("hel"),
						Code:    http.StatusNoContent,
						ResHeader: map[string]string{
							"Upload-Offset": "8",
						},
					}).Run(handler, t)
				})

				if interopVersion != "3" && interopVersion != "4" && interopVersion != "5" {
					SubTest(t, "InvalidContentType", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
						handler, _ := NewHandler(Config{
							StoreComposer:              composer,
							EnableExperimentalProtocol: true,
						})

						(&httpTest{
							Method: "PATCH",
							URL:    "yes",
							ReqHeader: map[string]string{
								"Upload-Draft-Interop-Version": interopVersion,
								"Content-Type":                 "application/not-partial-upload",
								"Upload-Offset":                "0",
							},
							ReqBody: strings.NewReader("test"),
							Code:    http.StatusBadRequest,
							ResBody: "ERR_INVALID_CONTENT_TYPE: missing or invalid Content-Type header\n",
						}).Run(handler, t)
					})
				}
			})
		}
	})
}
