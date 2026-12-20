package autodesk

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/backend/autodesk/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/fstests"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeServer is an in memory implementation of the parts of the Autodesk
// APIs the backend uses. It is strict about what it accepts.
type fakeServer struct {
	t         testing.TB
	srv       *httptest.Server
	projectID string

	mu        sync.Mutex
	nextID    int
	folders   map[string]*fakeFolder
	items     map[string]*fakeItem
	versions  map[string]*fakeVersion
	objects   map[string][]byte // storage ID to data, nil if not uploaded yet
	uploads   map[string]*fakeUpload
	expireURL int      // number of PUTs to refuse as expired
	urlCalls  []string // queries used to get upload URLs
	pageSize  int
	minPart   int // minimum size of all parts but the last
}

type fakeFolder struct {
	id, parent, name string
	hidden           bool
}

type fakeItem struct {
	id, parent string
	hidden     bool
	tip        *fakeVersion
}

type fakeVersion struct {
	id, name, storageID string
	displayName         string
	sizeError           int64 // added to the size in listings
	item                *fakeItem
	modTime             time.Time
}

type fakeUpload struct {
	storageID string
	parts     map[int][]byte
}

const (
	fakeRoot = "urn:adsk.wipprod:fs.folder:co.root"
	fakeTop  = "urn:adsk.wipprod:fs.folder:co.top"
)

// newFakeServer starts a server with a project of the ID given
func newFakeServer(t testing.TB, projectID string) *fakeServer {
	s := &fakeServer{
		t:         t,
		projectID: projectID,
		folders: map[string]*fakeFolder{
			fakeRoot: {id: fakeRoot, name: "internal-root"},
			fakeTop:  {id: fakeTop, parent: fakeRoot, name: "Project Files"},
		},
		items:    map[string]*fakeItem{},
		versions: map[string]*fakeVersion{},
		objects:  map[string][]byte{},
		uploads:  map[string]*fakeUpload{},
		pageSize: 3, // small to test paging
		minPart:  int(minChunkSize),
	}
	s.srv = httptest.NewServer(s)
	t.Cleanup(s.srv.Close)
	return s
}

// hubID returns an ID of the same kind as the one of the project
func (s *fakeServer) hubID() string {
	return s.projectID[:2] + "hub"
}

// config returns the config for a remote using the server
func (s *fakeServer) config() configmap.Simple {
	return configmap.Simple{
		"type":       "autodesk",
		"client_id":  "id",
		"endpoint":   s.srv.URL,
		"hub_id":     s.hubID(),
		"project_id": s.projectID,
		"token":      `{"access_token":"secret","token_type":"Bearer","refresh_token":"r","expiry":"2099-01-01T00:00:00Z"}`,
	}
}

// fail is an error to return to the client
type fail struct {
	code int
	text string
}

func failf(code int, format string, a ...any) {
	panic(fail{code, fmt.Sprintf(format, a...)})
}

func (s *fakeServer) newID(prefix string) string {
	s.nextID++
	return prefix + strconv.Itoa(s.nextID)
}

func (s *fakeServer) isDocs() bool {
	return strings.HasPrefix(s.projectID, "b.")
}

// ServeHTTP handles all the calls
func (s *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		e := recover()
		if e == nil {
			return
		}
		f, ok := e.(fail)
		if !ok {
			panic(e)
		}
		w.WriteHeader(f.code)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"errors": []map[string]string{{"status": strconv.Itoa(f.code), "code": "FAKE", "detail": f.text}},
		})
	}()
	if strings.HasPrefix(r.URL.Path, "/s3/") {
		s.serveS3(w, r, body)
		return
	}
	if r.Header.Get("Authorization") != "Bearer secret" {
		failf(401, "bad authorization")
	}
	var parts []string
	for part := range strings.SplitSeq(strings.Trim(r.URL.EscapedPath(), "/"), "/") {
		part, err := url.PathUnescape(part)
		if err != nil {
			failf(400, "bad path")
		}
		parts = append(parts, part)
	}
	var result any
	switch {
	case parts[0] == "project":
		result = s.serveProject(r, parts[2:])
	case parts[0] == "data" && len(parts) >= 5 && parts[3] == s.projectID:
		result = s.serveData(r, parts[4:], body)
	case parts[0] == "oss" && len(parts) == 7:
		result = s.serveOSS(r, "urn:adsk.objects:os.object:"+parts[3]+"/"+parts[5], parts[6], body)
	default:
		failf(404, "unknown path %q", r.URL.Path)
	}
	if r.Method == "POST" && parts[0] == "data" {
		w.WriteHeader(http.StatusCreated)
	}
	_ = json.NewEncoder(w).Encode(result)
}

// serveS3 uploads parts and downloads objects with signed URLs
func (s *fakeServer) serveS3(w http.ResponseWriter, r *http.Request, body []byte) {
	if r.Header.Get("Authorization") != "" {
		failf(400, "signed URLs must be used without authorization")
	}
	q := r.URL.Query()
	if r.Method == "GET" {
		data := s.objects[q.Get("id")]
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
		return
	}
	if s.expireURL > 0 {
		s.expireURL--
		failf(403, "Request has expired")
	}
	if len(r.TransferEncoding) != 0 {
		failf(501, "chunked encoding is not supported")
	}
	part, _ := strconv.Atoi(q.Get("part"))
	s.uploads[q.Get("key")].parts[part] = body
}

// serveOSS handles signed URLs
func (s *fakeServer) serveOSS(r *http.Request, storageID, action string, body []byte) any {
	data, found := s.objects[storageID]
	if !found {
		failf(404, "object not found")
	}
	q := r.URL.Query()
	switch r.Method + " " + action {
	case "GET signeds3download":
		sum := sha1.Sum(data)
		return map[string]any{
			"status": "complete",
			"url":    s.srv.URL + "/s3/?id=" + url.QueryEscape(storageID),
			"size":   len(data),
			"sha1":   strings.ToUpper(hex.EncodeToString(sum[:])),
		}
	case "GET signeds3upload":
		s.urlCalls = append(s.urlCalls, q.Get("firstPart")+"+"+q.Get("parts"))
		key := q.Get("uploadKey")
		if key == "" {
			if q.Get("firstPart") != "1" {
				failf(400, "must start at the first part")
			}
			key = s.newID("key")
			s.uploads[key] = &fakeUpload{storageID: storageID, parts: map[int][]byte{}}
		} else if s.uploads[key] == nil {
			failf(404, "upload not found")
		}
		first, _ := strconv.Atoi(q.Get("firstPart"))
		count, _ := strconv.Atoi(q.Get("parts"))
		if count < 1 || count > 25 {
			failf(400, "bad number of parts")
		}
		var urls []string
		for i := range count {
			urls = append(urls, fmt.Sprintf("%s/s3/?key=%s&part=%d", s.srv.URL, key, first+i))
		}
		return map[string]any{"uploadKey": key, "urls": urls}
	case "POST signeds3upload":
		var request api.CompleteUpload
		if json.Unmarshal(body, &request) != nil || s.uploads[request.UploadKey] == nil {
			failf(400, "bad request")
		}
		upload := s.uploads[request.UploadKey]
		data := []byte{}
		for i := 1; i <= len(upload.parts); i++ {
			part, found := upload.parts[i]
			if !found || (i < len(upload.parts) && len(part) < s.minPart) {
				failf(400, "part %d missing or too small", i)
			}
			data = append(data, part...)
		}
		if len(upload.parts) == 0 || int64(len(data)) != request.Size {
			// This is reported with a 200 response
			return map[string]any{
				"uploadKey": request.UploadKey, "status": "error", "reason": "size mismatch",
				"size": map[string]int64{"expected": request.Size, "detected": int64(len(data))},
			}
		}
		s.objects[storageID] = data
		return map[string]any{"objectId": storageID, "size": len(data)}
	}
	failf(404, "unknown action")
	return nil
}

// serveProject handles hubs, projects and top folders
func (s *fakeServer) serveProject(r *http.Request, parts []string) any {
	project := api.Resource{
		Type: "projects", ID: s.projectID, Attributes: &api.Attributes{Name: "My Project"},
		Relationships: &api.Relationships{RootFolder: api.NewRelationship("folders", fakeRoot)},
	}
	switch {
	case len(parts) == 1:
		return api.List{Data: []api.Resource{
			{Type: "hubs", ID: "b.other", Attributes: &api.Attributes{Name: "Other Hub"}},
			{Type: "hubs", ID: s.hubID(), Attributes: &api.Attributes{Name: "My Hub"}},
		}}
	case len(parts) == 3 && parts[1] == s.hubID():
		return api.List{Data: []api.Resource{project}}
	case len(parts) == 4 && parts[3] == s.projectID:
		return api.Document{Data: project}
	case len(parts) == 5 && parts[4] == "topFolders" && s.isDocs():
		return api.List{Data: []api.Resource{s.folder(s.folders[fakeTop])}}
	}
	failf(404, "not found")
	return nil
}

func (s *fakeServer) folder(f *fakeFolder) api.Resource {
	hidden, now := f.hidden, time.Now()
	return api.Resource{
		Type: "folders", ID: f.id,
		Attributes: &api.Attributes{Name: f.name, Hidden: &hidden, LastModifiedTime: &now},
	}
}

func (s *fakeServer) item(i *fakeItem) api.Resource {
	hidden := i.hidden
	return api.Resource{
		Type: "items", ID: i.id,
		Attributes:    &api.Attributes{DisplayName: "reserved", Hidden: &hidden},
		Relationships: &api.Relationships{Tip: api.NewRelationship("versions", i.tip.id)},
	}
}

func (s *fakeServer) version(v *fakeVersion) api.Resource {
	size := int64(len(s.objects[v.storageID])) + v.sizeError
	mimeType, _, _ := strings.Cut(mime.TypeByExtension(path.Ext(v.name)), ";")
	out := api.Resource{
		Type: "versions", ID: v.id,
		Attributes:    &api.Attributes{Name: v.name, DisplayName: v.displayName, LastModifiedTime: &v.modTime, StorageSize: &size, MimeType: mimeType},
		Relationships: &api.Relationships{},
	}
	if v.storageID != "" {
		out.Relationships.Storage = api.NewRelationship("objects", v.storageID)
	}
	return out
}

// checkName checks the name can be used in the folder
func (s *fakeServer) checkName(parent, name, ignoreID string) {
	if name == "" || len(name) > 255 || strings.ContainsAny(name, "<>:\"/\\|?*`\n\r\t\x00\f$") {
		failf(400, "bad name %q", name)
	}
	if folder := s.folders[parent]; folder == nil || folder.hidden {
		failf(404, "parent not found")
	}
	if parent == fakeRoot && s.isDocs() {
		failf(403, "can't create in root")
	}
	for _, f := range s.folders {
		if f.parent == parent && f.name == name && !f.hidden && f.id != ignoreID {
			failf(409, "folder %q exists", name)
		}
	}
	for _, i := range s.items {
		if i.parent == parent && i.tip.name == name && !i.hidden && i.id != ignoreID {
			failf(409, "file %q exists", name)
		}
	}
}

// addVersion adds a version to the item from the storage or the version to copy from
func (s *fakeServer) addVersion(item *fakeItem, data *api.Resource, copyFrom string) *fakeVersion {
	v := &fakeVersion{id: s.newID("urn:adsk.wipprod:fs.file:vf.x?version="), item: item, modTime: time.Now()}
	if copyFrom != "" {
		src := s.versions[copyFrom]
		if src == nil || !s.isDocs() {
			failf(400, "bad copyFrom")
		}
		v.storageID = src.storageID
	} else {
		v.storageID = data.StorageID()
		s.checkExtension(data, "versions", "File")
		if s.objects[v.storageID] == nil {
			failf(400, "storage %q not uploaded", v.storageID)
		}
	}
	v.name = data.Name()
	v.displayName = v.name
	s.versions[v.id] = v
	return v
}

func (s *fakeServer) checkExtension(data *api.Resource, resourceType, name string) {
	want := resourceType + ":autodesk.core:" + name
	if s.isDocs() {
		want = resourceType + ":autodesk.bim360:" + name
	}
	if data.Attributes == nil || data.Attributes.Extension == nil || data.Attributes.Extension.Type != want || data.Attributes.Extension.Version != "1.0" {
		failf(400, "bad extension, want %q", want)
	}
}

// serveData handles folders, items, versions and storage
func (s *fakeServer) serveData(r *http.Request, parts []string, body []byte) any {
	var doc api.Document
	if r.Method != "GET" {
		if r.Header.Get("Content-Type") != "application/vnd.api+json" {
			failf(415, "bad content type")
		}
		if err := json.Unmarshal(body, &doc); err != nil || doc.JSONAPI.Version != "1.0" || doc.Data.Type == "" {
			failf(400, "bad document")
		}
	}
	data, relationships := &doc.Data, doc.Data.Relationships
	if relationships == nil {
		relationships = &api.Relationships{}
	}
	copyFrom := r.URL.Query().Get("copyFrom")
	if len(parts) > 1 {
		switch parts[0] {
		case "folders":
			folder := s.folders[parts[1]]
			if folder == nil || folder.hidden {
				failf(404, "folder not found")
			}
			if r.Method == "GET" {
				return s.contents(r, folder.id)
			}
			if data.ID != folder.id {
				failf(400, "ID mismatch")
			}
			parent, name := folder.parent, folder.name
			if data.Attributes != nil && data.Attributes.Name != "" {
				name = data.Attributes.Name
			}
			if relationships.Parent != nil {
				if !s.isDocs() {
					failf(400, "can't move")
				}
				parent = relationships.Parent.Data.ID
			}
			if data.IsHidden() {
				folder.hidden = true
			} else {
				s.checkName(parent, name, folder.id)
				folder.parent, folder.name = parent, name
			}
			return api.Document{Data: s.folder(folder)}
		case "items":
			item := s.items[parts[1]]
			if item == nil {
				failf(404, "item not found")
			}
			if r.Method == "GET" {
				return api.Document{Data: s.version(item.tip)}
			}
			switch {
			case data.ID != item.id:
				failf(400, "ID mismatch")
			case relationships.Parent != nil && s.isDocs():
				parent := relationships.Parent.Data.ID
				s.checkName(parent, item.tip.name, item.id)
				item.parent = parent
			case data.Attributes != nil && data.Attributes.DisplayName != "" && !s.isDocs():
				s.checkName(item.parent, data.Attributes.DisplayName, item.id)
				item.tip.displayName = data.Attributes.DisplayName
				if item.tip.name[len(item.tip.name)-4:] != ".f3d" {
					item.tip.name = item.tip.displayName
				}
			default:
				failf(400, "not supported")
			}
			return api.Document{Data: s.item(item)}
		}
		failf(404, "unknown resource")
	}
	switch parts[0] {
	case "folders":
		s.checkExtension(data, "folders", "Folder")
		folder := &fakeFolder{parent: relationships.Parent.Data.ID, name: data.Name()}
		s.checkName(folder.parent, folder.name, "")
		folder.id = s.newID("urn:adsk.wipprod:fs.folder:co.")
		s.folders[folder.id] = folder
		return api.Document{Data: s.folder(folder)}
	case "storage":
		if s.folders[relationships.Target.Data.ID] == nil || data.Name() == "" {
			failf(400, "bad target")
		}
		id := s.newID("urn:adsk.objects:os.object:wip.dm.prod/") + ".dat"
		s.objects[id] = nil
		return api.Document{Data: api.Resource{Type: "objects", ID: id}}
	case "items":
		if len(doc.Included) != 1 || data.TipID() != doc.Included[0].ID {
			failf(400, "bad included")
		}
		item := &fakeItem{parent: relationships.Parent.Data.ID}
		s.checkName(item.parent, doc.Included[0].Name(), "")
		if copyFrom == "" {
			s.checkExtension(data, "items", "File")
		}
		item.tip = s.addVersion(item, &doc.Included[0], copyFrom)
		item.id = s.newID("urn:adsk.wipprod:dm.lineage:")
		s.items[item.id] = item
		return api.Document{Data: s.item(item), Included: []api.Resource{s.version(item.tip)}}
	case "versions":
		var item *fakeItem
		if relationships.Item != nil {
			item = s.items[relationships.Item.Data.ID]
		} else if version := s.versions[copyFrom]; version != nil {
			item = version.item
		}
		if item == nil {
			failf(404, "item not found")
		}
		if ext := data.Attributes.Extension; ext != nil && ext.Type == api.VersionTypeDeleted {
			item.hidden = true
			return api.Document{Data: api.Resource{Type: "versions", ID: "deleted"}}
		}
		s.checkName(item.parent, data.Name(), item.id)
		item.tip = s.addVersion(item, data, copyFrom)
		// Leave out some info as the API doesn't always have it
		out := s.version(item.tip)
		out.Attributes.StorageSize = nil
		return api.Document{Data: out}
	}
	failf(404, "unknown collection")
	return nil
}

// contents returns a page of the contents of a folder
func (s *fakeServer) contents(r *http.Request, id string) any {
	if id == fakeRoot && s.isDocs() {
		failf(403, "can't read root")
	}
	var all []api.Resource
	for _, folder := range s.folders {
		if folder.parent == id && !folder.hidden {
			all = append(all, s.folder(folder))
		}
	}
	for _, item := range s.items {
		if item.parent == id && !item.hidden {
			all = append(all, s.item(item))
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	page, _ := strconv.Atoi(r.URL.Query().Get("page[number]"))
	start := min(page*s.pageSize, len(all))
	end := min(start+s.pageSize, len(all))
	result := api.List{Data: all[start:end]}
	if end < len(all) {
		result.Links.Next = &api.Link{Href: "next"}
	}
	for _, resource := range result.Data {
		if item := s.items[resource.ID]; item != nil {
			result.Included = append(result.Included, s.version(item.tip))
		}
	}
	return result
}

// TestFake runs the integration tests against the fake server
func TestFake(t *testing.T) {
	if *fstest.RemoteName != "" {
		t.Skip("skipping as -remote is set")
	}
	for _, test := range []struct {
		name, projectID, root string
		allProjects           bool
	}{
		{"Docs", "b.project", "My Project/Project Files", true},
		{"Fusion", "a.project", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newFakeServer(t, test.projectID)
			s.pageSize = 50
			s.minPart = 1
			if !s.isDocs() {
				// Directories can only be renamed, not moved, which the
				// tests don't allow for. See TestFusionRename.
				ci := fs.GetConfig(context.Background())
				old := ci.DisableFeatures
				ci.DisableFeatures = []string{"DirMove"}
				defer func() { ci.DisableFeatures = old }()
			}
			name := "TestAutodeskFake" + test.name
			var extra []fstests.ExtraConfigItem
			m := s.config()
			if test.allProjects {
				delete(m, "project_id")
			}
			for key, value := range m {
				extra = append(extra, fstests.ExtraConfigItem{Name: name, Key: key, Value: value})
			}
			fstests.Run(t, &fstests.Opt{
				RemoteName:  name + ":" + test.root,
				NilObject:   (*Object)(nil),
				ExtraConfig: extra,
				QuickTestOK: true,
				// Uploading is the same for both so only test it once
				ChunkedUpload: fstests.ChunkedUploadConfig{Skip: !s.isDocs()},
			})
		})
	}
}

func newTestFs(t *testing.T, s *fakeServer, root string) *Fs {
	return newTestFsConfig(t, s.config(), root)
}

func newTestFsConfig(t *testing.T, config configmap.Simple, root string) *Fs {
	regInfo, err := fs.Find("autodesk")
	require.NoError(t, err)
	m := fs.ConfigMap("", regInfo.Options, "test", config)
	f, err := NewFs(context.Background(), "test", root, m)
	require.NoError(t, err)
	return f.(*Fs)
}

func put(t *testing.T, f *Fs, remote string, data []byte) fs.Object {
	info := object.NewStaticObjectInfo(remote, time.Now(), int64(len(data)), true, nil, nil)
	o, err := f.Put(context.Background(), bytes.NewReader(data), info)
	require.NoError(t, err)
	return o
}

func read(t *testing.T, o fs.Object) []byte {
	in, err := o.Open(context.Background())
	require.NoError(t, err)
	data, err := io.ReadAll(in)
	require.NoError(t, err)
	require.NoError(t, in.Close())
	return data
}

func TestDocsRoot(t *testing.T) {
	ctx := context.Background()
	s := newFakeServer(t, "b.project")
	f := newTestFs(t, s, "")

	entries, err := f.List(ctx, "")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "Project Files", entries[0].Remote())

	assert.ErrorContains(t, f.Mkdir(ctx, "new"), "can't create files or folders in the root")
	info := object.NewStaticObjectInfo("file", time.Now(), 1, true, nil, nil)
	_, err = f.Put(ctx, strings.NewReader("x"), info)
	assert.ErrorContains(t, err, "can't create files or folders in the root")
	assert.Error(t, f.Rmdir(ctx, ""))
	assert.Error(t, f.Purge(ctx, ""))

	// Top level folders must not be deleted or moved
	assert.ErrorContains(t, f.Rmdir(ctx, "Project Files"), "top level folder")
	assert.ErrorContains(t, f.Purge(ctx, "Project Files"), "top level folder")
	assert.ErrorContains(t, f.DirMove(ctx, f, "Project Files", "renamed"), "top level folder")
	assert.ErrorContains(t, newTestFs(t, s, "Project Files").Purge(ctx, ""), "top level folder")
	assert.False(t, s.folders[fakeTop].hidden)
	require.NoError(t, f.Mkdir(ctx, "Project Files/sub"))
	assert.NoError(t, f.Rmdir(ctx, "Project Files/sub"))
}

func TestAllProjects(t *testing.T) {
	ctx := context.Background()
	for _, projectID := range []string{"a.project", "b.project"} {
		s := newFakeServer(t, projectID)
		m := s.config()
		delete(m, "project_id")
		f := newTestFsConfig(t, m, "")

		entries, err := f.List(ctx, "")
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, "My Project", entries[0].Remote())

		o := put(t, f, "My Project/Project Files/dir/file", []byte("hello"))
		o, err = f.NewObject(ctx, o.Remote())
		require.NoError(t, err)
		assert.Equal(t, "hello", string(read(t, o)))
		sub := newTestFsConfig(t, m, "My Project/Project Files/dir")
		_, err = sub.NewObject(ctx, "file")
		require.NoError(t, err)

		// Projects can't be changed
		info := object.NewStaticObjectInfo("file", time.Now(), 1, true, nil, nil)
		_, err = f.Put(ctx, strings.NewReader("x"), info)
		assert.ErrorContains(t, err, "outside of a project")
		assert.ErrorContains(t, f.Mkdir(ctx, "New Project"), "can't create projects")
		assert.ErrorContains(t, f.Rmdir(ctx, "My Project"), "not empty")
		assert.ErrorContains(t, f.Purge(ctx, "My Project"), "is a project")
		assert.ErrorContains(t, newTestFsConfig(t, m, "My Project").Purge(ctx, ""), "is a project")
		assert.ErrorContains(t, f.DirMove(ctx, f, "My Project", "My Project/x"), "is a project")
		if projectID == "b.project" {
			assert.ErrorContains(t, f.Purge(ctx, "My Project/Project Files"), "top level folder")
		}
		assert.Equal(t, 3, len(s.folders))
		assert.NoError(t, f.Purge(ctx, "My Project/Project Files/dir"))
	}
}

func TestPaging(t *testing.T) {
	s := newFakeServer(t, "b.project")
	f := newTestFs(t, s, "Project Files")
	for i := range 10 {
		put(t, f, fmt.Sprintf("file%d.txt", i), []byte("hello"))
	}
	entries, err := f.List(context.Background(), "")
	require.NoError(t, err)
	assert.Len(t, entries, 10)
	_, err = f.NewObject(context.Background(), "file9.txt")
	assert.NoError(t, err)
}

func TestUploadManyPartsWithExpiredURLs(t *testing.T) {
	s := newFakeServer(t, "b.project")
	f := newTestFs(t, s, "Project Files")
	f.opt.ChunkSize = minChunkSize
	s.expireURL = 1
	data := bytes.Repeat([]byte("0123456789abcdef"), 27*int(minChunkSize)/16)
	data = append(data, "the end"...)
	o := put(t, f, "big.bin", data)
	assert.Equal(t, int64(len(data)), o.Size())
	assert.True(t, bytes.Equal(data, read(t, o)))
	assert.Equal(t, "1+25", s.urlCalls[0])

	// URLs which never work give an error
	s.expireURL = 1000
	info := object.NewStaticObjectInfo("fail.bin", time.Now(), 1, true, nil, nil)
	_, err := f.Put(context.Background(), strings.NewReader("x"), info)
	assert.ErrorContains(t, err, "failed to upload part 1")
}

func TestUpdateMakesVersion(t *testing.T) {
	s := newFakeServer(t, "b.project")
	f := newTestFs(t, s, "Project Files")
	first := put(t, f, "file.txt", []byte("one")).(*Object)
	second := put(t, f, "file.txt", []byte("two")).(*Object)
	assert.Equal(t, first.id, second.id)
	assert.NotEqual(t, first.versionID, second.versionID)
	assert.Equal(t, int64(3), second.Size())
	assert.Equal(t, "two", string(read(t, second)))
}

func TestMoveUndoesRename(t *testing.T) {
	ctx := context.Background()
	s := newFakeServer(t, "b.project")
	f := newTestFs(t, s, "Project Files")
	src := put(t, f, "src.txt", []byte("src"))
	put(t, f, "dir/dst.txt", []byte("dst"))
	_, err := f.Move(ctx, src, "dir/dst.txt")
	require.ErrorContains(t, err, "failed to move")
	_, err = f.NewObject(ctx, "src.txt")
	assert.NoError(t, err)
}

func TestMoveCollidesBothWays(t *testing.T) {
	ctx := context.Background()
	s := newFakeServer(t, "b.project")
	f := newTestFs(t, s, "Project Files")
	src := put(t, f, "a", []byte("src"))
	put(t, f, "b", []byte("b"))
	put(t, f, "dir/a", []byte("dir/a"))
	_, err := f.Move(ctx, src, "dir/b")
	require.NoError(t, err)
	for remote, want := range map[string]string{"b": "b", "dir/a": "dir/a", "dir/b": "src"} {
		o, err := f.NewObject(ctx, remote)
		require.NoError(t, err)
		assert.Equal(t, want, string(read(t, o)))
	}
	_, err = f.NewObject(ctx, "a")
	assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
}

func TestFusionRename(t *testing.T) {
	ctx := context.Background()
	s := newFakeServer(t, "a.project")
	f := newTestFs(t, s, "")
	put(t, f, "dir/file", []byte("x"))
	require.NoError(t, f.DirMove(ctx, f, "dir", "renamed"))
	assert.Equal(t, fs.ErrorCantDirMove, f.DirMove(ctx, f, "renamed", "other/renamed"))
	o, err := f.NewObject(ctx, "renamed/file")
	require.NoError(t, err)
	o, err = f.Move(ctx, o, "renamed/file2")
	require.NoError(t, err)
	assert.Equal(t, "renamed/file2", o.Remote())
	_, err = f.Move(ctx, o, "file2")
	assert.Equal(t, fs.ErrorCantMove, err)
	_, err = f.Copy(ctx, o, "file2")
	assert.Equal(t, fs.ErrorCantCopy, err)
}

func TestFusionNative(t *testing.T) {
	ctx := context.Background()
	s := newFakeServer(t, "a.project")
	f := newTestFs(t, s, "designs")
	put(t, f, "upload", []byte("design"))
	for _, version := range s.versions {
		version.name = "01234567-89ab-cdef-0123-456789abcdef.f3d"
		version.displayName = "m2.5"
		version.sizeError = -2
	}
	entries, err := f.List(ctx, "")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "m2.5.f3d", entries[0].Remote())
	assert.Equal(t, int64(6), entries[0].Size())
	o, err := f.NewObject(ctx, "m2.5.f3d")
	require.NoError(t, err)
	assert.Equal(t, "design", string(read(t, o)))

	// Things which would damage it must fail, not fall back to copying
	info := object.NewStaticObjectInfo("m2.5.f3d", time.Now(), 1, true, nil, nil)
	_, err = f.Put(ctx, strings.NewReader("x"), info)
	assert.ErrorContains(t, err, "can't overwrite")
	assert.ErrorContains(t, o.Update(ctx, strings.NewReader("x"), info), "can't overwrite")
	_, err = f.Move(ctx, o, "dir/m2.5.f3d")
	assert.ErrorContains(t, err, "can't move")
	_, err = f.Move(ctx, o, "m2.5.step")
	assert.ErrorContains(t, err, "can't change the extension")

	o, err = f.Move(ctx, o, "m3.f3d")
	require.NoError(t, err)
	for _, item := range s.items {
		assert.Equal(t, "m3", item.tip.displayName)
	}
	_, err = f.NewObject(ctx, "m3.f3d")
	require.NoError(t, err)
	require.NoError(t, o.Remove(ctx))
}

func TestFusionSize(t *testing.T) {
	s := newFakeServer(t, "a.project")
	f := newTestFs(t, s, "")
	put(t, f, "Robot.iam", []byte("assembly and parts"))
	for _, version := range s.versions {
		version.sizeError = -10
	}
	o, err := f.NewObject(context.Background(), "Robot.iam")
	require.NoError(t, err)
	assert.Equal(t, int64(18), o.Size())
}

func TestNoStorage(t *testing.T) {
	ctx := context.Background()
	s := newFakeServer(t, "b.project")
	f := newTestFs(t, s, "Project Files")
	put(t, f, "dataset", []byte("x"))
	for _, version := range s.versions {
		version.storageID = ""
	}
	o, err := f.NewObject(ctx, "dataset")
	require.NoError(t, err)
	assert.False(t, o.Storable())
	_, err = o.Open(ctx)
	assert.ErrorContains(t, err, "no data in storage")
}

func TestConfig(t *testing.T) {
	ctx := context.Background()
	s := newFakeServer(t, "b.project")
	m := s.config()
	delete(m, "hub_id")
	delete(m, "project_id")

	out, err := Config(ctx, "test", m, fs.ConfigIn{State: "hub"})
	require.NoError(t, err)
	assert.Equal(t, "hub_done", out.State)
	require.Len(t, out.Option.Examples, 2)
	assert.Equal(t, s.hubID(), out.Option.Examples[1].Value)
	assert.Equal(t, "My Hub", out.Option.Examples[1].Help)

	out, err = Config(ctx, "test", m, fs.ConfigIn{State: "hub_done", Result: s.hubID()})
	require.NoError(t, err)
	assert.Equal(t, "project", out.State)

	out, err = Config(ctx, "test", m, fs.ConfigIn{State: "project"})
	require.NoError(t, err)
	assert.Equal(t, "project_done", out.State)
	require.Len(t, out.Option.Examples, 2)
	assert.Equal(t, allProjects, out.Option.Examples[0].Value)
	assert.Equal(t, "b.project", out.Option.Examples[1].Value)

	_, err = Config(ctx, "test", m, fs.ConfigIn{State: "project_done", Result: "b.project"})
	require.NoError(t, err)
	assert.Equal(t, s.hubID(), m["hub_id"])
	assert.Equal(t, "b.project", m["project_id"])
	_, err = Config(ctx, "test", m, fs.ConfigIn{State: "project_done", Result: allProjects})
	require.NoError(t, err)
	assert.Equal(t, "", m["project_id"])

	delete(m, "client_id")
	_, err = Config(ctx, "test", m, fs.ConfigIn{})
	assert.Equal(t, errNoClientID, err)
}

func TestOAuthConfig(t *testing.T) {
	public := getOAuthConfig(&Options{ClientID: "id", Endpoint: defaultEndpoint})
	assert.True(t, public.UsePKCE)
	assert.Equal(t, "https://developer.api.autodesk.com/authentication/v2/token", public.TokenURL)
	private := getOAuthConfig(&Options{ClientID: "id", ClientSecret: "secret", Endpoint: defaultEndpoint})
	assert.False(t, private.UsePKCE)
	assert.Equal(t, "secret", private.ClientSecret)
}

func TestObjectPath(t *testing.T) {
	got, err := objectPath("urn:adsk.objects:os.object:wip.dm.emea.2/a b.dwg")
	require.NoError(t, err)
	assert.Equal(t, "/oss/v2/buckets/wip.dm.emea.2/objects/a+b.dwg", got)
	for _, bad := range []string{"", "urn:x", "urn:adsk.objects:os.object:bucket", "urn:adsk.objects:os.object:/key"} {
		_, err = objectPath(bad)
		assert.Error(t, err, bad)
	}
}
