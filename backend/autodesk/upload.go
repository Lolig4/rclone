// Upload for autodesk
//
// Uploads go straight to S3 using signed URLs. The steps are:
//
//   - create a storage object for the file name and folder
//   - get signed URLs for the parts and upload the parts to them
//   - complete the upload which puts the parts together
//   - create an item or a version which refers to the storage object

package autodesk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/rclone/rclone/backend/autodesk/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/chunksize"
	"github.com/rclone/rclone/lib/multipart"
	"github.com/rclone/rclone/lib/rest"
)

const (
	minChunkSize      = fs.SizeSuffix(5 * 1024 * 1024)
	defaultChunkSize  = fs.SizeSuffix(8 * 1024 * 1024)
	maxUploadParts    = 10000
	maxURLsPerRequest = 25 // maximum number of signed URLs we can ask for at once
	urlExpiryMinutes  = 60 // maximum lifetime of the signed URLs
	maxURLTries       = 3  // number of URLs to try for each part as they may expire
)

var warnStreamUpload sync.Once

// checkUploadChunkSize checks the chunk size is allowed
func checkUploadChunkSize(cs fs.SizeSuffix) error {
	if cs < minChunkSize {
		return fmt.Errorf("%s is less than %s", cs, minChunkSize)
	}
	return nil
}

// setUploadChunkSize changes the chunk size, returning the old one
func (f *Fs) setUploadChunkSize(cs fs.SizeSuffix) (old fs.SizeSuffix, err error) {
	err = checkUploadChunkSize(cs)
	if err == nil {
		old, f.opt.ChunkSize = f.opt.ChunkSize, cs
	}
	return old, err
}

// chunkWriter uploads a file in chunks
type chunkWriter struct {
	o           *Object      // object being uploaded - has the ID set if it exists
	leaf        string       // name of the file
	directoryID string       // directory the file is in
	storageID   string       // storage object we are uploading to
	ossPath     string       // path of the storage object
	parts       int          // number of parts or -1 if unknown
	written     atomic.Int64 // number of bytes uploaded

	mu        sync.Mutex     // protects the below
	uploadKey string         // identifies the upload
	urls      map[int]string // unused signed URLs by part number, starting from 1
}

// upload the data to the object
//
// If the object hasn't got an ID then this looks for an existing file.
func (o *Object) upload(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	_, err := multipart.UploadMultipart(ctx, src, in, multipart.UploadMultipartOptions{
		Open:        objectUploader{o},
		OpenOptions: options,
	})
	return err
}

// objectUploader is an fs.OpenChunkWriter which writes to an Object
type objectUploader struct {
	o *Object
}

// OpenChunkWriter returns the chunk size and a ChunkWriter
func (u objectUploader) OpenChunkWriter(ctx context.Context, _ string, src fs.ObjectInfo, options ...fs.OpenOption) (info fs.ChunkWriterInfo, writer fs.ChunkWriter, err error) {
	return u.o.openChunkWriter(ctx, src)
}

// OpenChunkWriter returns the chunk size and a ChunkWriter
//
// Pass in the remote and the src object
// You can also use options to hint at the desired chunk size
func (f *Fs) OpenChunkWriter(ctx context.Context, remote string, src fs.ObjectInfo, options ...fs.OpenOption) (info fs.ChunkWriterInfo, writer fs.ChunkWriter, err error) {
	o := &Object{
		fs:     f,
		remote: remote,
	}
	return o.openChunkWriter(ctx, src)
}

// openChunkWriter starts an upload to the object
func (o *Object) openChunkWriter(ctx context.Context, src fs.ObjectInfo) (info fs.ChunkWriterInfo, writer fs.ChunkWriter, err error) {
	f := o.fs
	size := src.Size()
	chunkSize := f.opt.ChunkSize
	w := &chunkWriter{
		o:     o,
		parts: -1,
		urls:  make(map[int]string),
	}
	if size < 0 {
		warnStreamUpload.Do(func() {
			fs.Logf(f, "Streaming uploads using chunk size %v will have maximum file size of %v",
				chunkSize, fs.SizeSuffix(int64(chunkSize)*maxUploadParts))
		})
	} else {
		chunkSize = chunksize.Calculator(src, size, maxUploadParts, chunkSize)
		w.parts = int(max(1, (size+int64(chunkSize)-1)/int64(chunkSize)))
	}

	// Find the directory and the existing file if any
	w.leaf, w.directoryID, err = f.dirCache.FindPath(ctx, o.remote, true)
	if err != nil {
		return info, nil, err
	}
	err = f.checkCreate(w.directoryID)
	if err != nil {
		return info, nil, err
	}
	if o.id == "" {
		existing, tip, err := f.findFile(ctx, w.directoryID, w.leaf)
		if err == nil {
			o.setMetaData(existing.ID, tip)
		} else if !errors.Is(err, fs.ErrorObjectNotFound) {
			return info, nil, err
		}
	}

	if o.native {
		return info, nil, errNative("overwrite")
	}

	// Create the storage object
	projectID, directoryURN := splitID(w.directoryID)
	var storage api.Document
	err = f.call(ctx, "POST", collectionPath(projectID, "storage"), nil, api.NewDocument(api.Resource{
		Type:       api.TypeObjects,
		Attributes: &api.Attributes{Name: f.opt.Enc.FromStandardName(w.leaf)},
		Relationships: &api.Relationships{
			Target: api.NewRelationship(api.TypeFolders, directoryURN),
		},
	}), &storage)
	if err != nil {
		return info, nil, fmt.Errorf("failed to create storage: %w", err)
	}
	w.storageID = storage.Data.ID
	w.ossPath, err = objectPath(w.storageID)
	if err != nil {
		return info, nil, err
	}

	info = fs.ChunkWriterInfo{
		ChunkSize:   int64(chunkSize),
		Concurrency: f.opt.UploadConcurrency,
	}
	return info, w, nil
}

// getURL returns a signed URL for uploading the part number given
//
// Part numbers start from 1. Each URL is only returned once so calling this
// again for the same part gets a fresh one.
func (w *chunkWriter) getURL(ctx context.Context, part int) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for w.urls[part] == "" {
		// The first request starts the upload so must start at part 1
		starting := w.uploadKey == ""
		first, count := part, maxURLsPerRequest
		if starting {
			first = 1
		}
		if w.parts >= 0 {
			count = min(count, w.parts-first+1)
		}
		params := url.Values{
			"firstPart":         {strconv.Itoa(first)},
			"parts":             {strconv.Itoa(count)},
			"minutesExpiration": {strconv.Itoa(urlExpiryMinutes)},
		}
		if !starting {
			params.Set("uploadKey", w.uploadKey)
		}
		var result api.SignedUpload
		err := w.o.fs.call(ctx, "GET", w.ossPath+"/signeds3upload", params, nil, &result)
		if err != nil {
			return "", fmt.Errorf("failed to get upload URLs: %w", err)
		}
		if result.UploadKey == "" || len(result.URLs) == 0 {
			return "", errors.New("no upload URLs returned")
		}
		w.uploadKey = result.UploadKey
		for i, signedURL := range result.URLs {
			w.urls[first+i] = signedURL
		}
	}
	signedURL := w.urls[part]
	delete(w.urls, part)
	return signedURL, nil
}

// WriteChunk will write chunk number with reader bytes, where chunk number >= 0
func (w *chunkWriter) WriteChunk(ctx context.Context, chunkNumber int, reader io.ReadSeeker) (bytesWritten int64, err error) {
	part := chunkNumber + 1
	size, err := reader.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, fmt.Errorf("failed to find size of chunk: %w", err)
	}
	for try := 1; ; try++ {
		signedURL, err := w.getURL(ctx, part)
		if err != nil {
			return 0, err
		}
		opts := rest.Opts{
			Method:        "PUT",
			RootURL:       signedURL,
			Body:          reader,
			ContentLength: &size,
			NoResponse:    true,
		}
		var resp *http.Response
		err = w.o.fs.pacer.Call(func() (bool, error) {
			_, err := reader.Seek(0, io.SeekStart)
			if err != nil {
				return false, err
			}
			resp, err = w.o.fs.s3.Call(ctx, &opts)
			return shouldRetry(ctx, resp, err)
		})
		if err == nil {
			break
		}
		if resp == nil || resp.StatusCode != http.StatusForbidden || try >= maxURLTries {
			return 0, fmt.Errorf("failed to upload part %d: %w", part, err)
		}
		fs.Debugf(w.o, "Upload URL for part %d was refused, getting a new one", part)
	}
	w.written.Add(size)
	return size, nil
}

// Close complete chunked writer finalising the file.
func (w *chunkWriter) Close(ctx context.Context) error {
	f := w.o.fs
	opts := rest.Opts{
		Method: "POST",
		Path:   w.ossPath + "/signeds3upload",
	}
	request := api.CompleteUpload{
		UploadKey: w.uploadKey,
		Size:      w.written.Load(),
	}
	var result api.CompleteUploadResponse
	err := f.pacer.Call(func() (bool, error) {
		resp, err := f.srv.CallJSON(ctx, &opts, &request, &result)
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		return fmt.Errorf("failed to complete upload: %w", err)
	}
	if !result.OK() {
		return fmt.Errorf("failed to complete upload: %s: %s", result.Status, result.Reason)
	}

	var tip *api.Resource
	if w.o.id != "" {
		tip, err = f.createVersion(ctx, w.o.id, w.leaf, w.storageID, "", false)
		if err != nil {
			return fmt.Errorf("failed to create version: %w", err)
		}
	} else {
		w.o.id, tip, err = f.createItem(ctx, w.directoryID, w.leaf, w.storageID, "")
		if err != nil {
			return fmt.Errorf("failed to create file: %w", err)
		}
	}
	return w.o.finalize(ctx, tip)
}

// Abort chunk write
//
// You can and should call Abort without calling Close.
func (w *chunkWriter) Abort(ctx context.Context) error {
	// There is no call for this, unfinished uploads expire on their own
	return nil
}
