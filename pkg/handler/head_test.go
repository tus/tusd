package handler_test

import (
	"net/http"
	"testing"

	"github.com/golang/mock/gomock"
	. "github.com/tus/tusd/v2/pkg/handler"
)

func TestHead(t *testing.T) {
	SubTest(t, "Status", func(t *testing.T, store *MockFullDataStore, _ *StoreComposer) {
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
				Offset: 11,
				Size:   44,
				MetaData: map[string]string{
					"name":  "lunrjs.png",
					"empty": "",
				},
			}, nil),
			lock.EXPECT().Unlock().Return(nil),
		)

		composer := NewStoreComposer()
		composer.UseCore(store)
		composer.UseLocker(locker)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		res := (&httpTest{
			Method: "HEAD",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
			},
			Code: http.StatusOK,
			ResHeader: map[string]string{
				"Upload-Offset":  "11",
				"Upload-Length":  "44",
				"Content-Length": "44",
				"Cache-Control":  "no-store",
			},
		}).Run(handler, t)

		// Since the order of a map is not guaranteed in Go, we need to be prepared
		// for the case, that the order of the metadata may have been changed
		if v := res.Header().Get("Upload-Metadata"); v != "name bHVucmpzLnBuZw==,empty " &&
			v != "empty ,name bHVucmpzLnBuZw==" {
			t.Errorf("Expected valid metadata (got '%s')", v)
		}
	})

	SubTest(t, "UploadNotFoundFail", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		store.EXPECT().GetUpload(gomock.Any(), "no").Return(nil, ErrNotFound)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		res := (&httpTest{
			Method: "HEAD",
			URL:    "no",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
			},
			Code: http.StatusNotFound,
			ResHeader: map[string]string{
				"Cache-Control": "no-store",
			},
		}).Run(handler, t)

		if res.Body.String() != "" {
			t.Errorf("Expected empty body for failed HEAD request")
		}

		// The error is shared between requests, so it must not be modified.
		if _, ok := ErrNotFound.HTTPResponse.Header["Cache-Control"]; ok {
			t.Errorf("Expected ErrNotFound to not be modified")
		}
	})

	SubTest(t, "UploadGoneFail", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		// Data stores can return their own errors, e.g. for expired uploads.
		store.EXPECT().GetUpload(gomock.Any(), "expired").Return(nil, NewError("ERR_UPLOAD_EXPIRED", "upload expired", http.StatusGone))

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		(&httpTest{
			Method: "HEAD",
			URL:    "expired",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
			},
			Code: http.StatusGone,
			ResHeader: map[string]string{
				"Cache-Control": "no-store",
			},
		}).Run(handler, t)
	})

	SubTest(t, "InvalidVersionFail", func(t *testing.T, _ *MockFullDataStore, composer *StoreComposer) {
		// The store must not be called, since the request must not be processed.
		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		res := (&httpTest{
			Method: "HEAD",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "0.0.1",
			},
			Code: http.StatusPreconditionFailed,
			ResHeader: map[string]string{
				"Tus-Version":   "1.0.0",
				"Tus-Resumable": "1.0.0",
				"Upload-Offset": "",
			},
		}).Run(handler, t)

		if res.Body.String() != "" {
			t.Errorf("Expected empty body for failed HEAD request")
		}
	})

	SubTest(t, "MissingVersion", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload := NewMockFullUpload(ctrl)

		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				Offset: 5,
				Size:   10,
			}, nil),
		)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		// Browsers and download tools do not include the Tus-Resumable header.
		(&httpTest{
			Method: "HEAD",
			URL:    "yes",
			Code:   http.StatusOK,
			ResHeader: map[string]string{
				"Upload-Offset": "5",
				"Tus-Version":   "",
			},
		}).Run(handler, t)
	})

	SubTest(t, "DeferLengthHeader", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload := NewMockFullUpload(ctrl)

		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				SizeIsDeferred: true,
				Size:           0,
			}, nil),
		)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		(&httpTest{
			Method: "HEAD",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
			},
			Code: http.StatusOK,
			ResHeader: map[string]string{
				"Upload-Defer-Length": "1",
			},
		}).Run(handler, t)
	})

	SubTest(t, "NoDeferLengthHeader", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		upload := NewMockFullUpload(ctrl)

		gomock.InOrder(
			store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
			upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
				SizeIsDeferred: false,
				Size:           10,
			}, nil),
		)

		handler, _ := NewHandler(Config{
			StoreComposer: composer,
		})

		(&httpTest{
			Method: "HEAD",
			URL:    "yes",
			ReqHeader: map[string]string{
				"Tus-Resumable": "1.0.0",
			},
			Code: http.StatusOK,
			ResHeader: map[string]string{
				"Upload-Defer-Length": "",
			},
		}).Run(handler, t)
	})

	SubTest(t, "ExperimentalProtocol", func(t *testing.T, _ *MockFullDataStore, _ *StoreComposer) {
		for _, interopVersion := range []string{"3", "4", "5", "6"} {
			SubTest(t, "InteropVersion"+interopVersion, func(t *testing.T, _ *MockFullDataStore, _ *StoreComposer) {
				SubTest(t, "IncompleteUpload", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
					ctrl := gomock.NewController(t)
					defer ctrl.Finish()
					upload := NewMockFullUpload(ctrl)

					gomock.InOrder(
						store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
						upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
							SizeIsDeferred: false,
							Size:           10,
							Offset:         5,
						}, nil),
					)

					handler, _ := NewHandler(Config{
						StoreComposer:              composer,
						EnableExperimentalProtocol: true,
					})

					(&httpTest{
						Method: "HEAD",
						URL:    "yes",
						ReqHeader: map[string]string{
							"Upload-Draft-Interop-Version": interopVersion,
						},
						Code: http.StatusNoContent,
						ResHeader: addIETFUploadCompleteHeader(map[string]string{
							"Upload-Draft-Interop-Version": interopVersion,
							"Upload-Offset":                "5",
							"Upload-Length":                "10",
							"Upload-Limit":                 "min-size=0,max-size=10",
						}, false, interopVersion),
					}).Run(handler, t)
				})

				SubTest(t, "CompleteUpload", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
					ctrl := gomock.NewController(t)
					defer ctrl.Finish()
					upload := NewMockFullUpload(ctrl)

					gomock.InOrder(
						store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
						upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
							SizeIsDeferred: false,
							Size:           10,
							Offset:         10,
						}, nil),
					)

					handler, _ := NewHandler(Config{
						StoreComposer:              composer,
						EnableExperimentalProtocol: true,
					})

					(&httpTest{
						Method: "HEAD",
						URL:    "yes",
						ReqHeader: map[string]string{
							"Upload-Draft-Interop-Version": interopVersion,
						},
						Code: http.StatusNoContent,
						ResHeader: addIETFUploadCompleteHeader(map[string]string{
							"Upload-Draft-Interop-Version": interopVersion,
							"Upload-Offset":                "10",
							"Upload-Length":                "10",
							"Upload-Limit":                 "min-size=0,max-size=10",
						}, true, interopVersion),
					}).Run(handler, t)
				})

				SubTest(t, "DeferredLength", func(t *testing.T, store *MockFullDataStore, composer *StoreComposer) {
					ctrl := gomock.NewController(t)
					defer ctrl.Finish()
					upload := NewMockFullUpload(ctrl)

					gomock.InOrder(
						store.EXPECT().GetUpload(gomock.Any(), "yes").Return(upload, nil),
						upload.EXPECT().GetInfo(gomock.Any()).Return(FileInfo{
							SizeIsDeferred: true,
							Offset:         5,
						}, nil),
					)

					handler, _ := NewHandler(Config{
						StoreComposer:              composer,
						EnableExperimentalProtocol: true,
						MaxSize:                    400,
					})

					(&httpTest{
						Method: "HEAD",
						URL:    "yes",
						ReqHeader: map[string]string{
							"Upload-Draft-Interop-Version": interopVersion,
						},
						Code: http.StatusNoContent,
						ResHeader: addIETFUploadCompleteHeader(map[string]string{
							"Upload-Draft-Interop-Version": interopVersion,
							"Upload-Offset":                "5",
							"Upload-Length":                "",
							"Upload-Limit":                 "min-size=0,max-size=400",
						}, false, interopVersion),
					}).Run(handler, t)
				})
			})
		}
	})
}
