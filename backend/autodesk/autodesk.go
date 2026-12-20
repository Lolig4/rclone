// Package autodesk provides an interface to Autodesk Docs (Autodesk
// Construction Cloud / Forma, BIM 360 Docs) and Fusion Team
package autodesk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/backend/autodesk/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/list"
	"github.com/rclone/rclone/lib/dircache"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/lib/oauthutil"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/rclone/rclone/lib/random"
	"github.com/rclone/rclone/lib/rest"
	"golang.org/x/oauth2"
)

const (
	defaultEndpoint    = "https://developer.api.autodesk.com"
	authPath           = "/authentication/v2/authorize"
	tokenPath          = "/authentication/v2/token"
	jsonAPIContentType = "application/vnd.api+json"
	storagePrefix      = "urn:adsk.objects:os.object:"
	docsProjectPrefix  = "b."       // Docs hub and project IDs start with this, Fusion Team ones with "a."
	projectsRootID     = "projects" // directory ID of the list of projects
	allProjects        = "all"      // used in the config for all the projects
	pageLimit          = 200        // maximum allowed by the API
	minSleep           = 10 * time.Millisecond
	maxSleep           = 10 * time.Second
	decayConstant      = 2 // bigger for slower decay, exponential
)

var errNoClientID = errors.New("client_id is required: create your own app at https://aps.autodesk.com/hubs/ - see https://rclone.org/autodesk/ for instructions")

// Register with Fs
func init() {
	fs.Register(&fs.RegInfo{
		Name:        "autodesk",
		Description: "Autodesk Docs (ACC, Forma, BIM 360) and Fusion Team",
		NewFs:       NewFs,
		Config:      Config,
		Options: append([]fs.Option{{
			Name: config.ConfigClientID,
			Help: `Client ID of your Autodesk Platform Services app.

This is required. Rclone does not come with a client ID for Autodesk so
you need to [create your own](/autodesk/#creating-your-own-app).`,
			Required:  true,
			Sensitive: true,
		}, {
			Name: config.ConfigClientSecret,
			Help: `Client Secret of your Autodesk Platform Services app.

Leave blank if the app is of the type "Desktop, Mobile, Single-Page
App", as those don't have a secret.`,
			Sensitive: true,
		}, {
			Name: "hub_id",
			Help: `ID of the hub (account or team) the project is in.

This starts with "b." for Autodesk Docs and with "a." for Fusion Team.`,
			Sensitive: true,
		}, {
			Name: "project_id",
			Help: `ID of the project to use.

Leave blank to show all the projects in the hub as top level
directories, e.g. "remote:My Project/directory".

This starts with "b." for Autodesk Docs and with "a." for Fusion Team.`,
			Sensitive: true,
		}, {
			Name: "root_folder_id",
			Help: `ID of the folder to use as the root.

Leave blank normally to use the top level of the project. This can only
be used with "project_id".

This looks like "urn:adsk.wipprod:fs.folder:co.XXXXXXXXXXXXXXXX".`,
			Advanced:  true,
			Sensitive: true,
		}, {
			Name: "chunk_size",
			Help: `Chunk size to use for uploading.

All files are uploaded in chunks of this size. It must be at least 5 MiB.
It is increased automatically for very large files to stay below the
limit of 10,000 chunks.

Note that "--autodesk-upload-concurrency" chunks of this size are
buffered in memory per transfer.`,
			Default:  defaultChunkSize,
			Advanced: true,
		}, {
			Name:     "upload_concurrency",
			Help:     `Concurrency for chunked uploads.`,
			Default:  4,
			Advanced: true,
		}, {
			Name: "endpoint",
			Help: `Endpoint of the Autodesk Platform Services API.

Leave blank normally.`,
			Default:  defaultEndpoint,
			Advanced: true,
		}, {
			Name:     config.ConfigEncoding,
			Help:     config.ConfigEncodingHelp,
			Advanced: true,
			// Reserved characters are <>:"/\|?*`$ and \n \r \t \0 \f
			Default: (encoder.Display |
				encoder.EncodeWin |
				encoder.EncodeBackSlash |
				encoder.EncodeBackQuote |
				encoder.EncodeDollar |
				encoder.EncodeLeftSpace |
				encoder.EncodeRightSpace |
				encoder.EncodeRightPeriod |
				encoder.EncodeInvalidUtf8),
		}}, sharedOptions()...),
	})
}

// sharedOptions returns the shared OAuth options except for the client ID
// and secret as they need a different help here
func sharedOptions() (out []fs.Option) {
	for _, opt := range oauthutil.SharedOptions {
		if opt.Name != config.ConfigClientID && opt.Name != config.ConfigClientSecret {
			out = append(out, opt)
		}
	}
	return out
}

// Options defines the configuration for this backend
type Options struct {
	ClientID          string               `config:"client_id"`
	ClientSecret      string               `config:"client_secret"`
	HubID             string               `config:"hub_id"`
	ProjectID         string               `config:"project_id"`
	RootFolderID      string               `config:"root_folder_id"`
	ChunkSize         fs.SizeSuffix        `config:"chunk_size"`
	UploadConcurrency int                  `config:"upload_concurrency"`
	Endpoint          string               `config:"endpoint"`
	Enc               encoder.MultiEncoder `config:"encoding"`
}

// Fs represents a remote Autodesk project
type Fs struct {
	name         string             // name of this remote
	root         string             // the path we are working on
	opt          Options            // parsed options
	features     *fs.Features       // optional features
	srv          *rest.Client       // the connection to the API
	s3           *rest.Client       // unauthenticated connection for signed URLs
	dirCache     *dircache.DirCache // Map of directory path to directory id
	pacer        *fs.Pacer          // pacer for API calls
	projectRoots *sync.Map          // directory IDs of the root folders of the projects seen
}

// Object describes an Autodesk file
//
// Will definitely have info but maybe not meta
type Object struct {
	fs          *Fs       // what this object is part of
	remote      string    // The remote path
	hasMetaData bool      // whether info below has been set
	id          string    // ID of the item including the project
	versionID   string    // ID of the latest version
	storageID   string    // ID of the OSS object with the data - may be ""
	size        int64     // size of the object or -1 if unknown
	modTime     time.Time // modification time of the object
	mimeType    string    // content type
	ext         string    // extension of the internal name if the file has one
	native      bool      // set if made by Fusion, the API doesn't have ext in the name then

	mu      sync.Mutex // protects the below and size
	checked bool       // set if size and sha1 have been read from storage
	sha1    string     // SHA-1 from storage or "" if it doesn't have one
}

// ------------------------------------------------------------

// Name of the remote (as passed into NewFs)
func (f *Fs) Name() string {
	return f.name
}

// Root of the remote (as passed into NewFs)
func (f *Fs) Root() string {
	return f.root
}

// String converts this Fs to a string
func (f *Fs) String() string {
	return fmt.Sprintf("autodesk root '%s'", f.root)
}

// Features returns the optional features of this Fs
func (f *Fs) Features() *fs.Features {
	return f.features
}

// The IDs of directories and items used in this backend are made from the
// ID of the project and the ID (URN) of the folder or item as both are
// needed to access them.

// joinID makes an ID from the ID of the project and the URN
func joinID(projectID, urn string) string {
	return projectID + "/" + urn
}

// splitID splits an ID into the ID of the project and the URN
func splitID(id string) (projectID, urn string) {
	projectID, urn, _ = strings.Cut(id, "/")
	return projectID, urn
}

// getURN returns the URN part of an ID
func getURN(id string) string {
	_, urn := splitID(id)
	return urn
}

// isDocs returns whether the hub, project, directory or item with the ID
// is in Autodesk Docs rather than in Fusion Team
func isDocs(id string) bool {
	return strings.HasPrefix(id, docsProjectPrefix)
}

// sameProject returns whether the IDs are in the same project
func sameProject(id1, id2 string) bool {
	project1, _ := splitID(id1)
	project2, _ := splitID(id2)
	return project1 == project2
}

// extension returns the extension for creating a resource of the type given
func extension(projectID, resourceType string) *api.Extension {
	schema, name := "core", "File"
	if isDocs(projectID) {
		schema = "bim360"
	}
	if resourceType == api.TypeFolders {
		name = "Folder"
	}
	return api.NewExtension(resourceType + ":autodesk." + schema + ":" + name)
}

// parsePath parses a remote 'url'
func parsePath(path string) (root string) {
	return strings.Trim(path, "/")
}

// retryErrorCodes is a slice of error codes that we will retry
var retryErrorCodes = []int{
	429, // Too Many Requests.
	500, // Internal Server Error
	502, // Bad Gateway
	503, // Service Unavailable
	504, // Gateway Timeout
}

// shouldRetry returns a boolean as to whether this resp and err
// deserve to be retried.  It returns the err as a convenience
func shouldRetry(ctx context.Context, resp *http.Response, err error) (bool, error) {
	if fserrors.ContextError(ctx, &err) {
		return false, err
	}
	if err != nil && resp != nil && resp.StatusCode == http.StatusTooManyRequests {
		if seconds, parseErr := strconv.Atoi(resp.Header.Get("Retry-After")); parseErr == nil && seconds > 0 {
			return true, pacer.RetryAfterError(err, time.Duration(seconds)*time.Second)
		}
	}
	return fserrors.ShouldRetry(err) || fserrors.ShouldRetryHTTP(resp, retryErrorCodes), err
}

// errorHandler parses a non 2xx error response into an error
func errorHandler(resp *http.Response) error {
	errResponse := new(api.Error)
	err := rest.DecodeJSON(resp, errResponse)
	if err != nil {
		fs.Debugf(nil, "Couldn't decode error response: %v", err)
	}
	errResponse.StatusCode = resp.StatusCode
	errResponse.Status = resp.Status
	return errResponse
}

// getOAuthConfig makes the OAuth config for the options
func getOAuthConfig(opt *Options) *oauthutil.Config {
	conf := &oauthutil.Config{
		Scopes:      []string{"data:read", "data:write", "data:create"},
		AuthURL:     opt.Endpoint + authPath,
		TokenURL:    opt.Endpoint + tokenPath,
		ClientID:    opt.ClientID,
		RedirectURL: oauthutil.RedirectLocalhostURL,
	}
	if opt.ClientSecret == "" {
		// Apps without a secret must use PKCE and send their ID in the body
		conf.UsePKCE = true
		conf.AuthStyle = oauth2.AuthStyleInParams
	} else {
		conf.ClientSecret = opt.ClientSecret
		conf.AuthStyle = oauth2.AuthStyleInHeader
	}
	return conf
}

// parseOptions reads and checks the options
func parseOptions(m configmap.Mapper) (*Options, error) {
	opt := new(Options)
	err := configstruct.Set(m, opt)
	if err != nil {
		return nil, err
	}
	opt.Endpoint = strings.TrimRight(opt.Endpoint, "/")
	if opt.Endpoint == "" {
		opt.Endpoint = defaultEndpoint
	}
	if opt.ClientID == "" {
		return nil, errNoClientID
	}
	return opt, nil
}

// newFs makes an Fs which can make API calls but hasn't got a root yet
func newFs(ctx context.Context, name, root string, m configmap.Mapper, opt *Options) (*Fs, error) {
	client, _, err := oauthutil.NewClient(ctx, name, m, getOAuthConfig(opt))
	if err != nil {
		return nil, fmt.Errorf("failed to configure Autodesk: %w", err)
	}
	f := &Fs{
		name:         name,
		root:         root,
		opt:          *opt,
		srv:          rest.NewClient(client).SetRoot(opt.Endpoint).SetErrorHandler(errorHandler),
		s3:           rest.NewClient(fshttp.NewClient(ctx)),
		projectRoots: new(sync.Map),
		pacer:        fs.NewPacer(ctx, pacer.NewDefault(pacer.MinSleep(minSleep), pacer.MaxSleep(maxSleep), pacer.DecayConstant(decayConstant))),
	}
	return f, nil
}

// Config configures the remote, choosing the hub and the project
func Config(ctx context.Context, name string, m configmap.Mapper, in fs.ConfigIn) (*fs.ConfigOut, error) {
	opt, err := parseOptions(m)
	if err != nil {
		return nil, err
	}
	if in.State == "" {
		return oauthutil.ConfigOut("hub", &oauthutil.Options{
			OAuth2Config: getOAuthConfig(opt),
		})
	}
	f, err := newFs(ctx, name, "", m, opt)
	if err != nil {
		return nil, err
	}
	choose := func(state, option, help, apiPath string, extra ...fs.OptionExample) (*fs.ConfigOut, error) {
		var items []fs.OptionExample
		err := f.listAll(ctx, apiPath, nil, func(item *api.Resource, _ *api.Resource) error {
			items = append(items, fs.OptionExample{Value: item.ID, Help: item.Name()})
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("failed to list %s: %w", help, err)
		}
		if len(items) == 0 {
			return nil, fmt.Errorf("no %s found - has the app been added to the account? See https://rclone.org/autodesk/#giving-the-app-access-to-autodesk-docs", help)
		}
		items = append(extra, items...)
		out, err := fs.ConfigChooseExclusiveFixed(state, option, "Choose from the "+help, items)
		if err != nil {
			return nil, err
		}
		if out.Option == nil {
			return out, nil // only one item so no question to ask
		}
		// Default to the current value when reconfiguring
		current, _ := m.Get(strings.TrimPrefix(option, "config_"))
		for _, item := range items {
			if item.Value == current {
				out.Option.Default = current
			}
		}
		return out, nil
	}
	switch in.State {
	case "hub":
		return choose("hub_done", "config_hub_id", "hubs", hubsPath())
	case "hub_done":
		m.Set("hub_id", in.Result)
		return fs.ConfigGoto("project")
	case "project":
		return choose("project_done", "config_project_id", "projects", projectsPath(opt.HubID),
			fs.OptionExample{Value: allProjects, Help: "All projects, shown as top level directories"})
	case "project_done":
		projectID := in.Result
		if projectID == allProjects {
			projectID = ""
		}
		m.Set("project_id", projectID)
		return nil, nil
	}
	return nil, fmt.Errorf("unknown state %q", in.State)
}

// NewFs constructs an Fs from the path, container:path
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	opt, err := parseOptions(m)
	if err != nil {
		return nil, err
	}
	if opt.RootFolderID != "" && opt.ProjectID == "" {
		return nil, errors.New("project_id must be set when using root_folder_id")
	}
	if opt.HubID == "" {
		return nil, fmt.Errorf("hub_id must be set - please run \"rclone config reconnect %s:\"", name)
	}
	err = checkUploadChunkSize(opt.ChunkSize)
	if err != nil {
		return nil, fmt.Errorf("autodesk: chunk size: %w", err)
	}
	root = parsePath(root)
	f, err := newFs(ctx, name, root, m, opt)
	if err != nil {
		return nil, err
	}
	f.features = (&fs.Features{
		CanHaveEmptyDirectories: true,
		ReadMimeType:            true,
		SlowHash:                true,
		DuplicateFiles:          !isDocs(opt.HubID),
	}).Fill(ctx, f)

	// Find the root folder
	rootID := projectsRootID
	if opt.RootFolderID != "" {
		rootID = joinID(opt.ProjectID, opt.RootFolderID)
	} else if opt.ProjectID != "" {
		rootID, err = f.getProjectRootID(ctx)
		if err != nil {
			return nil, err
		}
	}
	f.dirCache = dircache.New(root, rootID, f)

	// Find the current root
	err = f.dirCache.FindRoot(ctx, false)
	if err != nil {
		// Assume it is a file
		newRoot, remote := dircache.SplitPath(root)
		tempF := *f
		tempF.dirCache = dircache.New(newRoot, rootID, &tempF)
		tempF.root = newRoot
		// Make new Fs which is the parent
		err = tempF.dirCache.FindRoot(ctx, false)
		if err != nil {
			// No root so return old f
			return f, nil
		}
		_, err := tempF.NewObject(ctx, remote)
		if err != nil {
			if errors.Is(err, fs.ErrorObjectNotFound) {
				// File doesn't exist so return old f
				return f, nil
			}
			return nil, err
		}
		f.features.Fill(ctx, &tempF)
		// XXX: update the old f here instead of returning tempF, since
		// `features` were already filled with functions having *f as a receiver.
		// See https://github.com/rclone/rclone/issues/2182
		f.dirCache = tempF.dirCache
		f.root = tempF.root
		// return an error with an fs which points to the parent
		return f, fs.ErrorIsFile
	}
	return f, nil
}

// hubsPath returns the path to list the hubs
func hubsPath() string {
	return "/project/v1/hubs"
}

// projectsPath returns the path to list the projects in the hub
func projectsPath(hubID string) string {
	return "/project/v1/hubs/" + url.QueryEscape(hubID) + "/projects"
}

// dataPath returns a path for the resource
//
// id is the ID of the resource including the project.
func dataPath(resourceType, id string) string {
	projectID, urn := splitID(id)
	return collectionPath(projectID, resourceType) + "/" + url.QueryEscape(urn)
}

// collectionPath returns a path for making resources in the project
func collectionPath(projectID, resourceType string) string {
	return "/data/v1/projects/" + url.QueryEscape(projectID) + "/" + resourceType
}

// call does an API call with an optional request and response
func (f *Fs) call(ctx context.Context, method, apiPath string, params url.Values, request, response any) error {
	opts := rest.Opts{
		Method:     method,
		Path:       apiPath,
		Parameters: params,
	}
	if request != nil {
		// CallJSON overrides opts.ContentType
		opts.ExtraHeaders = map[string]string{"Content-Type": jsonAPIContentType}
	}
	return f.pacer.Call(func() (bool, error) {
		resp, err := f.srv.CallJSON(ctx, &opts, request, response)
		return shouldRetry(ctx, resp, err)
	})
}

// listAll calls fn for each resource in all pages of the collection
//
// If the resource is an item then tip is its latest version if known.
//
// If fn returns an error the listing stops and the error is returned.
func (f *Fs) listAll(ctx context.Context, apiPath string, params url.Values, fn func(item, tip *api.Resource) error) error {
	if params == nil {
		params = url.Values{}
	}
	for page := 0; ; page++ {
		if page > 0 {
			params.Set("page[number]", strconv.Itoa(page))
		}
		var result api.List
		err := f.call(ctx, "GET", apiPath, params, nil, &result)
		if err != nil {
			return err
		}
		versions := make(map[string]*api.Resource, len(result.Included))
		for i := range result.Included {
			if version := &result.Included[i]; version.Type == api.TypeVersions {
				versions[version.ID] = version
			}
		}
		for i := range result.Data {
			item := &result.Data[i]
			err = fn(item, versions[item.TipID()])
			if err != nil {
				return err
			}
		}
		if result.Links.Next == nil || result.Links.Next.Href == "" {
			return nil
		}
	}
}

// getProjectRootID finds the ID of the root folder of the project
func (f *Fs) getProjectRootID(ctx context.Context) (string, error) {
	var project api.Document
	err := f.call(ctx, "GET", projectsPath(f.opt.HubID)+"/"+url.QueryEscape(f.opt.ProjectID), nil, nil, &project)
	if err != nil {
		return "", fmt.Errorf("failed to read project: %w", err)
	}
	return f.projectRoot(&project.Data)
}

// projectRoot returns the directory ID of the root folder of the project
func (f *Fs) projectRoot(project *api.Resource) (string, error) {
	relationships := project.Relationships
	if relationships == nil || relationships.RootFolder == nil || relationships.RootFolder.Data == nil {
		return "", errors.New("project has no root folder")
	}
	rootID := joinID(project.ID, relationships.RootFolder.Data.ID)
	f.projectRoots.Store(rootID, true)
	return rootID, nil
}

// isProjectRoot returns whether the directory is the root of a project
func (f *Fs) isProjectRoot(dirID string) bool {
	_, found := f.projectRoots.Load(dirID)
	return found
}

// listProjects calls fn for every project in the hub as if it was a folder
func (f *Fs) listProjects(ctx context.Context, fn func(name string, info, tip *api.Resource) error) error {
	return f.listAll(ctx, projectsPath(f.opt.HubID), nil, func(project, _ *api.Resource) error {
		rootID, err := f.projectRoot(project)
		if err != nil {
			fs.Errorf(f, "Ignoring project %q: %v", project.Name(), err)
			return nil
		}
		info := &api.Resource{
			Type:       api.TypeFolders,
			ID:         rootID,
			Attributes: &api.Attributes{Name: project.Name()},
		}
		return fn(f.opt.Enc.ToStandardName(project.Name()), info, nil)
	})
}

// errFound is returned from the listDir callback to stop the listing
var errFound = errors.New("found")

// listDir calls fn for everything in the directory which isn't deleted
//
// Names are converted into standard names. For files info is the item and
// tip is the latest version, for directories tip is nil. The ID of info
// includes the project.
func (f *Fs) listDir(ctx context.Context, dirID string, fn func(name string, info, tip *api.Resource) error) error {
	if dirID == projectsRootID {
		return f.listProjects(ctx, fn)
	}
	projectID, _ := splitID(dirID)
	apiPath := dataPath(api.TypeFolders, dirID) + "/contents"
	params := url.Values{"page[limit]": {strconv.Itoa(pageLimit)}}
	if isDocs(projectID) && f.isProjectRoot(dirID) {
		// The root of a Docs project is full of internal folders and
		// is usually not readable. This returns the folders the user
		// can see.
		apiPath = projectsPath(f.opt.HubID) + "/" + url.QueryEscape(projectID) + "/topFolders"
		params = url.Values{"excludeDeleted": {"true"}}
	}
	return f.listAll(ctx, apiPath, params, func(info, tip *api.Resource) error {
		if info.IsHidden() {
			return nil
		}
		name := info.Name()
		info.ID = joinID(projectID, info.ID)
		switch info.Type {
		case api.TypeFolders:
			tip = nil
		case api.TypeItems:
			if tip == nil {
				var err error
				tip, err = f.getTip(ctx, info.ID)
				if err != nil {
					return fmt.Errorf("failed to read version of %q: %w", name, err)
				}
			}
			// The file name is on the version, not on the item
			if versionName, _, _ := tip.FileName(); versionName != "" {
				name = versionName
			}
		default:
			fs.Debugf(f, "Ignoring %q - unknown type %q", name, info.Type)
			return nil
		}
		return fn(f.opt.Enc.ToStandardName(name), info, tip)
	})
}

// getTip reads the latest version of an item
func (f *Fs) getTip(ctx context.Context, itemID string) (*api.Resource, error) {
	var result api.Document
	err := f.call(ctx, "GET", dataPath(api.TypeItems, itemID)+"/tip", nil, nil, &result)
	if err != nil {
		return nil, err
	}
	return &result.Data, nil
}

// findFile finds the file with the name leaf in the directory
//
// It returns fs.ErrorObjectNotFound if it wasn't found or
// fs.ErrorIsDir if it is a directory.
func (f *Fs) findFile(ctx context.Context, directoryID, leaf string) (info, tip *api.Resource, err error) {
	isDir := false
	err = f.listDir(ctx, directoryID, func(name string, item, version *api.Resource) error {
		if name != leaf {
			return nil
		}
		if item.Type == api.TypeFolders {
			isDir = true
			return nil
		}
		info, tip = item, version
		return errFound
	})
	if err != nil && err != errFound {
		return nil, nil, err
	}
	if info != nil {
		return info, tip, nil
	}
	if isDir {
		return nil, nil, fs.ErrorIsDir
	}
	return nil, nil, fs.ErrorObjectNotFound
}

// FindLeaf finds a directory of name leaf in the folder with ID pathID
func (f *Fs) FindLeaf(ctx context.Context, pathID, leaf string) (pathIDOut string, found bool, err error) {
	err = f.listDir(ctx, pathID, func(name string, info, _ *api.Resource) error {
		if name == leaf && info.Type == api.TypeFolders {
			pathIDOut = info.ID
			return errFound
		}
		return nil
	})
	if err == errFound {
		return pathIDOut, true, nil
	}
	return "", false, err
}

// checkCreate returns an error if nothing can be created in the directory
func (f *Fs) checkCreate(directoryID string) error {
	if directoryID == projectsRootID {
		return fserrors.NoRetryError(errors.New("can't create projects or files outside of a project - use a path starting with the name of a project"))
	}
	if isDocs(directoryID) && f.isProjectRoot(directoryID) {
		return fserrors.NoRetryError(errors.New("can't create files or folders in the root of an Autodesk Docs project - use a folder like \"Project Files\""))
	}
	return nil
}

// errNative returns the error for something which would damage a file made
// by Fusion
func errNative(action string) error {
	return fserrors.NoRetryError(fmt.Errorf("can't %s a file made by Fusion without losing its versions and references - use Fusion instead", action))
}

// checkTopFolder returns an error if path is a project or one of the top
// level folders of a Docs project. These can't be created again using the
// API so don't let the user lose them.
func (f *Fs) checkTopFolder(path string) error {
	depth := strings.Count(path, "/") + 1
	if f.opt.ProjectID == "" {
		depth--
		if depth == 0 {
			return fserrors.NoRetryError(fmt.Errorf("can't delete or move %q as it is a project", path))
		}
	}
	if isDocs(f.opt.HubID) && f.opt.RootFolderID == "" && depth == 1 {
		return fserrors.NoRetryError(fmt.Errorf("can't delete or move %q as it is a top level folder of an Autodesk Docs project", path))
	}
	return nil
}

// CreateDir makes a directory with pathID as parent and name leaf
func (f *Fs) CreateDir(ctx context.Context, pathID, leaf string) (newID string, err error) {
	err = f.checkCreate(pathID)
	if err != nil {
		return "", err
	}
	projectID, parentURN := splitID(pathID)
	request := api.NewDocument(api.Resource{
		Type: api.TypeFolders,
		Attributes: &api.Attributes{
			Name:      f.opt.Enc.FromStandardName(leaf),
			Extension: extension(projectID, api.TypeFolders),
		},
		Relationships: &api.Relationships{
			Parent: api.NewRelationship(api.TypeFolders, parentURN),
		},
	})
	var result api.Document
	err = f.call(ctx, "POST", collectionPath(projectID, api.TypeFolders), nil, request, &result)
	if err != nil {
		return "", err
	}
	return joinID(projectID, result.Data.ID), nil
}

// newObject makes an Object from the item and its latest version
func (f *Fs) newObject(remote string, info, tip *api.Resource) *Object {
	o := &Object{
		fs:     f,
		remote: remote,
	}
	o.setMetaData(info.ID, tip)
	return o
}

// NewObject finds the Object at remote.  If it can't be found
// it returns the error fs.ErrorObjectNotFound.
func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	o := &Object{
		fs:     f,
		remote: remote,
	}
	err := o.readMetaData(ctx)
	if err != nil {
		return nil, err
	}
	return o, nil
}

// List the objects and directories in dir into entries.  The
// entries can be returned in any order but should be for a
// complete directory.
//
// dir should be "" to list the root, and should not have
// trailing slashes.
//
// This should return ErrDirNotFound if the directory isn't
// found.
func (f *Fs) List(ctx context.Context, dir string) (entries fs.DirEntries, err error) {
	return list.WithListP(ctx, dir, f)
}

// ListP lists the objects and directories of the Fs starting
// from dir non recursively into out.
//
// dir should be "" to start from the root, and should not
// have trailing slashes.
//
// This should return ErrDirNotFound if the directory isn't
// found.
//
// It should call callback for each tranche of entries read.
// These need not be returned in any particular order.  If
// callback returns an error then the listing will stop
// immediately.
func (f *Fs) ListP(ctx context.Context, dir string, callback fs.ListRCallback) error {
	list := list.NewHelper(callback)
	directoryID, err := f.dirCache.FindDir(ctx, dir, false)
	if err != nil {
		return err
	}
	err = f.listDir(ctx, directoryID, func(name string, info, tip *api.Resource) error {
		remote := path.Join(dir, name)
		if info.Type == api.TypeFolders {
			// cache the directory ID for later lookups
			f.dirCache.Put(remote, info.ID)
			return list.Add(fs.NewDir(remote, info.ModTime()).SetID(getURN(info.ID)).SetParentID(getURN(directoryID)))
		}
		return list.Add(f.newObject(remote, info, tip))
	})
	if err != nil {
		return err
	}
	return list.Flush()
}

// Put the object
//
// Copy the reader in to the new object which is returned.
//
// The new object may have been created if an error is returned
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	o := &Object{
		fs:     f,
		remote: src.Remote(),
	}
	// This makes a new version if the object exists already
	err := o.upload(ctx, in, src, options...)
	if err != nil {
		return nil, err
	}
	return o, nil
}

// PutStream uploads to the remote path with the modTime given of indeterminate size
func (f *Fs) PutStream(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	return f.Put(ctx, in, src, options...)
}

// Mkdir creates the container if it doesn't exist
func (f *Fs) Mkdir(ctx context.Context, dir string) error {
	_, err := f.dirCache.FindDir(ctx, dir, true)
	return err
}

// patchFolder changes the attributes and the parent of a folder
func (f *Fs) patchFolder(ctx context.Context, id string, attributes *api.Attributes, relationships *api.Relationships) error {
	return f.call(ctx, "PATCH", dataPath(api.TypeFolders, id), nil, api.NewDocument(api.Resource{
		Type:          api.TypeFolders,
		ID:            getURN(id),
		Attributes:    attributes,
		Relationships: relationships,
	}), &api.Document{})
}

// purgeCheck removes the directory, if check is set then it refuses to do
// so if it has anything in
func (f *Fs) purgeCheck(ctx context.Context, dir string, check bool) error {
	fullPath := path.Join(f.root, dir)
	if fullPath == "" {
		return errors.New("can't purge root directory")
	}
	directoryID, err := f.dirCache.FindDir(ctx, dir, false)
	if err != nil {
		return err
	}
	if check {
		err = f.listDir(ctx, directoryID, func(string, *api.Resource, *api.Resource) error {
			return fs.ErrorDirectoryNotEmpty
		})
		if err != nil {
			return err
		}
	}
	err = f.checkTopFolder(fullPath)
	if err != nil {
		return err
	}
	// Folders can't be deleted, only hidden
	hidden := true
	err = f.patchFolder(ctx, directoryID, &api.Attributes{Hidden: &hidden}, nil)
	if err != nil {
		return fmt.Errorf("failed to delete directory: %w", err)
	}
	f.dirCache.FlushDir(dir)
	return nil
}

// Rmdir deletes the root folder
//
// Returns an error if it isn't empty
func (f *Fs) Rmdir(ctx context.Context, dir string) error {
	return f.purgeCheck(ctx, dir, true)
}

// Purge deletes all the files and the container
//
// Optional interface: Only implement this if you have a way of
// deleting all the files quicker than just running Remove() on the
// result of List()
func (f *Fs) Purge(ctx context.Context, dir string) error {
	return f.purgeCheck(ctx, dir, false)
}

// Precision return the precision of this Fs
func (f *Fs) Precision() time.Duration {
	return fs.ModTimeNotSupported
}

// Hashes returns the supported hash sets.
func (f *Fs) Hashes() hash.Set {
	return hash.Set(hash.SHA1)
}

// DirCacheFlush resets the directory cache - used in testing as an
// optional interface
func (f *Fs) DirCacheFlush() {
	f.dirCache.ResetRoot()
}

// createItem creates an item with its first version in the directory
//
// If copyFrom is set then the data comes from that version, otherwise it
// comes from storageID.
func (f *Fs) createItem(ctx context.Context, directoryID, leaf, storageID, copyFrom string) (itemID string, tip *api.Resource, err error) {
	const tipID = "1" // ID for the included version within this request
	projectID, directoryURN := splitID(directoryID)
	item := api.Resource{
		Type: api.TypeItems,
		Relationships: &api.Relationships{
			Tip:    api.NewRelationship(api.TypeVersions, tipID),
			Parent: api.NewRelationship(api.TypeFolders, directoryURN),
		},
	}
	version := api.Resource{
		Type:       api.TypeVersions,
		ID:         tipID,
		Attributes: &api.Attributes{Name: f.opt.Enc.FromStandardName(leaf)},
	}
	params := url.Values{}
	if copyFrom != "" {
		params.Set("copyFrom", copyFrom)
	} else {
		item.Attributes = &api.Attributes{
			DisplayName: version.Attributes.Name,
			Extension:   extension(projectID, api.TypeItems),
		}
		version.Attributes.Extension = extension(projectID, api.TypeVersions)
		version.Relationships = &api.Relationships{
			Storage: api.NewRelationship(api.TypeObjects, storageID),
		}
	}
	var result api.Document
	err = f.call(ctx, "POST", collectionPath(projectID, api.TypeItems), params, api.NewDocument(item, version), &result)
	if err != nil {
		return "", nil, err
	}
	for i := range result.Included {
		if result.Included[i].Type == api.TypeVersions {
			tip = &result.Included[i]
		}
	}
	return joinID(projectID, result.Data.ID), tip, nil
}

// createVersion adds a version to an existing item
//
// If copyFrom is set then the data comes from that version, otherwise it
// comes from storageID. Set isRename if copyFrom is a version of the item
// itself as the request is different then.
func (f *Fs) createVersion(ctx context.Context, itemID, leaf, storageID, copyFrom string, isRename bool) (tip *api.Resource, err error) {
	version := api.Resource{
		Type:       api.TypeVersions,
		Attributes: &api.Attributes{Name: f.opt.Enc.FromStandardName(leaf)},
	}
	projectID, itemURN := splitID(itemID)
	if !isRename {
		version.Relationships = &api.Relationships{
			Item: api.NewRelationship(api.TypeItems, itemURN),
		}
	}
	params := url.Values{}
	if copyFrom != "" {
		params.Set("copyFrom", copyFrom)
	} else {
		version.Attributes.Extension = extension(projectID, api.TypeVersions)
		version.Relationships.Storage = api.NewRelationship(api.TypeObjects, storageID)
	}
	var result api.Document
	err = f.call(ctx, "POST", collectionPath(projectID, api.TypeVersions), params, api.NewDocument(version), &result)
	if err != nil {
		return nil, err
	}
	return &result.Data, nil
}

// Copy src to this remote using server-side copy operations.
//
// This is stored with the remote path given.
//
// It returns the destination Object and a possible error.
//
// Will only be called if src.Fs().Name() == f.Name()
//
// If it isn't possible then return fs.ErrorCantCopy
func (f *Fs) Copy(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	srcObj, ok := src.(*Object)
	if !ok {
		fs.Debugf(src, "Can't copy - not same remote type")
		return nil, fs.ErrorCantCopy
	}
	err := srcObj.readMetaData(ctx)
	if err != nil {
		return nil, err
	}
	if !isDocs(srcObj.id) {
		fs.Debugf(src, "Can't copy - only supported in Autodesk Docs")
		return nil, fs.ErrorCantCopy
	}
	leaf, directoryID, err := f.dirCache.FindPath(ctx, remote, true)
	if err != nil {
		return nil, err
	}
	if !sameProject(srcObj.id, directoryID) {
		fs.Debugf(src, "Can't copy - not in the same project")
		return nil, fs.ErrorCantCopy
	}
	err = f.checkCreate(directoryID)
	if err != nil {
		return nil, err
	}
	dstObj := &Object{
		fs:     f,
		remote: remote,
	}
	var tip *api.Resource
	existing, _, err := f.findFile(ctx, directoryID, leaf)
	switch {
	case err == nil:
		if existing.ID == srcObj.id {
			return nil, errors.New("can't copy a file onto itself")
		}
		dstObj.id = existing.ID
		tip, err = f.createVersion(ctx, dstObj.id, leaf, "", srcObj.versionID, false)
	case errors.Is(err, fs.ErrorObjectNotFound):
		dstObj.id, tip, err = f.createItem(ctx, directoryID, leaf, "", srcObj.versionID)
	}
	if err != nil {
		return nil, err
	}
	return dstObj, dstObj.finalize(ctx, tip)
}

// rename changes the name of the file, returning the new latest version
func (f *Fs) rename(ctx context.Context, itemID, versionID, leaf string) (tip *api.Resource, err error) {
	if isDocs(itemID) {
		// Docs takes the name from the version so make a new one
		return f.createVersion(ctx, itemID, leaf, "", versionID, true)
	}
	err = f.call(ctx, "PATCH", dataPath(api.TypeItems, itemID), nil, api.NewDocument(api.Resource{
		Type:       api.TypeItems,
		ID:         getURN(itemID),
		Attributes: &api.Attributes{DisplayName: f.opt.Enc.FromStandardName(leaf)},
	}), &api.Document{})
	return nil, err
}

// Move src to this remote using server-side move operations.
//
// This is stored with the remote path given.
//
// It returns the destination Object and a possible error.
//
// Will only be called if src.Fs().Name() == f.Name()
//
// If it isn't possible then return fs.ErrorCantMove
func (f *Fs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	srcObj, ok := src.(*Object)
	if !ok {
		fs.Debugf(src, "Can't move - not same remote type")
		return nil, fs.ErrorCantMove
	}
	err := srcObj.readMetaData(ctx)
	if err != nil {
		return nil, err
	}
	srcLeaf, srcDirectoryID, err := srcObj.fs.dirCache.FindPath(ctx, srcObj.remote, false)
	if err != nil {
		return nil, err
	}
	leaf, directoryID, err := f.dirCache.FindPath(ctx, remote, true)
	if err != nil {
		return nil, err
	}
	if directoryID != srcDirectoryID {
		if !isDocs(srcObj.id) {
			if srcObj.native {
				// Don't let rclone download, upload and delete it
				return nil, errNative("move")
			}
			fs.Debugf(src, "Can't move - only supported in Autodesk Docs")
			return nil, fs.ErrorCantMove
		}
		if !sameProject(srcObj.id, directoryID) {
			fs.Debugf(src, "Can't move - not in the same project")
			return nil, fs.ErrorCantMove
		}
		err = f.checkCreate(directoryID)
		if err != nil {
			return nil, err
		}
	}

	// The API can't change the extension of files with an internal name
	newName, hasExt := strings.CutSuffix(leaf, srcObj.ext)
	if !hasExt || newName == "" {
		if srcObj.native {
			return nil, errNative("change the extension of")
		}
		fs.Debugf(src, "Can't move - can't change the extension")
		return nil, fs.ErrorCantMove
	}
	if srcObj.native {
		leaf, srcLeaf = newName, strings.TrimSuffix(srcLeaf, srcObj.ext)
	}

	// Renaming and moving are separate operations so find a name for the
	// file to have in between which isn't used in either directory.
	midLeaf := leaf
	if leaf != srcLeaf && directoryID != srcDirectoryID {
		midLeaf, err = f.intermediateName(ctx, srcDirectoryID, srcLeaf, directoryID, leaf)
		if err != nil {
			return nil, err
		}
	}

	dstObj := &Object{
		fs:     f,
		remote: remote,
		id:     srcObj.id,
	}
	var tip *api.Resource
	versionID := srcObj.versionID
	rename := func(newLeaf string) error {
		newTip, err := f.rename(ctx, srcObj.id, versionID, newLeaf)
		if err != nil {
			return fmt.Errorf("failed to rename to %q: %w", newLeaf, err)
		}
		if newTip != nil {
			tip, versionID = newTip, newTip.ID
		}
		return nil
	}
	if midLeaf != srcLeaf {
		err = rename(midLeaf)
		if err != nil {
			return nil, err
		}
	}
	if directoryID != srcDirectoryID {
		err = f.call(ctx, "PATCH", dataPath(api.TypeItems, srcObj.id), nil, api.NewDocument(api.Resource{
			Type: api.TypeItems,
			ID:   getURN(srcObj.id),
			Relationships: &api.Relationships{
				Parent: api.NewRelationship(api.TypeFolders, getURN(directoryID)),
			},
		}), &api.Document{})
		if err != nil {
			if midLeaf != srcLeaf {
				// Don't leave the source behind with the wrong name
				undoErr := rename(srcLeaf)
				if undoErr != nil {
					fs.Errorf(src, "Failed to undo rename to %q after failed move: %v", midLeaf, undoErr)
				}
			}
			return nil, fmt.Errorf("failed to move: %w", err)
		}
	}
	if midLeaf != leaf {
		err = rename(leaf)
		if err != nil {
			return nil, fmt.Errorf("file was moved but has the name %q: %w", midLeaf, err)
		}
	}
	return dstObj, dstObj.finalize(ctx, tip)
}

// intermediateName returns the name a file should have while it is moved
// from srcLeaf in srcDirectoryID to dstLeaf in dstDirectoryID
func (f *Fs) intermediateName(ctx context.Context, srcDirectoryID, srcLeaf, dstDirectoryID, dstLeaf string) (string, error) {
	used := func(directoryID, leaf string) (bool, error) {
		_, _, err := f.findFile(ctx, directoryID, leaf)
		if errors.Is(err, fs.ErrorObjectNotFound) {
			return false, nil
		}
		if errors.Is(err, fs.ErrorIsDir) {
			return true, nil
		}
		return err == nil, err
	}
	// rename then move
	isUsed, err := used(srcDirectoryID, dstLeaf)
	if err != nil || !isUsed {
		return dstLeaf, err
	}
	// move then rename
	isUsed, err = used(dstDirectoryID, srcLeaf)
	if err != nil || !isUsed {
		return srcLeaf, err
	}
	// rename, move and rename again
	return "rclone-move-" + random.String(8), nil
}

// DirMove moves src, srcRemote to this remote at dstRemote
// using server-side move operations.
//
// Will only be called if src.Fs().Name() == f.Name()
//
// If it isn't possible then return fs.ErrorCantDirMove
//
// If destination exists then return fs.ErrorDirExists
func (f *Fs) DirMove(ctx context.Context, src fs.Fs, srcRemote, dstRemote string) error {
	srcFs, ok := src.(*Fs)
	if !ok {
		fs.Debugf(src, "Can't move directory - not same remote type")
		return fs.ErrorCantDirMove
	}
	srcID, srcDirectoryID, srcLeaf, dstDirectoryID, dstLeaf, err := f.dirCache.DirMove(ctx, srcFs.dirCache, srcFs.root, srcRemote, f.root, dstRemote)
	if err != nil {
		return err
	}
	err = srcFs.checkTopFolder(path.Join(srcFs.root, srcRemote))
	if err != nil {
		return err
	}
	var attributes *api.Attributes
	if srcLeaf != dstLeaf {
		attributes = &api.Attributes{Name: f.opt.Enc.FromStandardName(dstLeaf)}
	}
	var relationships *api.Relationships
	if srcDirectoryID != dstDirectoryID {
		if !sameProject(srcID, dstDirectoryID) {
			fs.Debugf(src, "Can't move directory - not in the same project")
			return fs.ErrorCantDirMove
		}
		if !isDocs(srcID) {
			fs.Debugf(src, "Can't move directory - only supported in Autodesk Docs")
			return fs.ErrorCantDirMove
		}
		err = f.checkCreate(dstDirectoryID)
		if err != nil {
			return err
		}
		relationships = &api.Relationships{
			Parent: api.NewRelationship(api.TypeFolders, getURN(dstDirectoryID)),
		}
	}
	err = f.patchFolder(ctx, srcID, attributes, relationships)
	if err != nil {
		return err
	}
	srcFs.dirCache.FlushDir(srcRemote)
	return nil
}

// ------------------------------------------------------------

// Fs returns the parent Fs
func (o *Object) Fs() fs.Info {
	return o.fs
}

// Return a string version
func (o *Object) String() string {
	if o == nil {
		return "<nil>"
	}
	return o.remote
}

// Remote returns the remote path
func (o *Object) Remote() string {
	return o.remote
}

// Hash returns the SHA-1 of an object returning a lowercase hex string
//
// This needs an API call. Autodesk doesn't have the hash for all objects.
func (o *Object) Hash(ctx context.Context, t hash.Type) (string, error) {
	if t != hash.SHA1 {
		return "", hash.ErrUnsupported
	}
	if o.storageID == "" {
		return "", nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	err := o.readStorage(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to read hash: %w", err)
	}
	return o.sha1, nil
}

// readStorage reads the size and the hash from the storage if needed
//
// Call with o.mu held
func (o *Object) readStorage(ctx context.Context) error {
	if o.checked {
		return nil
	}
	download, err := o.getDownload(ctx)
	if err != nil {
		return err
	}
	o.checked = true
	o.sha1 = strings.ToLower(download.SHA1)
	if !isDocs(o.id) && download.URL != "" {
		o.size = download.Size
	}
	return nil
}

// Size returns the size of an object in bytes
func (o *Object) Size() int64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !isDocs(o.id) && o.storageID != "" {
		// The size in the listing is wrong for some of the files in
		// Fusion Team so read the real one. It is slightly wrong for
		// files made by Fusion, and for assemblies it is the size
		// without the parts they get delivered with.
		err := o.readStorage(context.TODO())
		if err != nil {
			fs.Errorf(o, "Failed to read size: %v", err)
		}
	}
	return o.size
}

// ModTime returns the modification time of the object
func (o *Object) ModTime(ctx context.Context) time.Time {
	return o.modTime
}

// SetModTime sets the modification time of the local fs object
func (o *Object) SetModTime(ctx context.Context, modTime time.Time) error {
	return fs.ErrorCantSetModTime
}

// Storable returns a boolean showing whether this object storable
//
// Some items, e.g. data sets, don't have any data which can be downloaded.
func (o *Object) Storable() bool {
	return o.storageID != ""
}

// ID returns the ID of the Object if known, or "" if not
func (o *Object) ID() string {
	return getURN(o.id)
}

// MimeType of an Object if known, "" otherwise
func (o *Object) MimeType(ctx context.Context) string {
	return o.mimeType
}

// setMetaData sets the metadata from the latest version of the item
func (o *Object) setMetaData(itemID string, tip *api.Resource) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.hasMetaData = true
	o.checked = false
	o.sha1 = ""
	o.id = itemID
	o.versionID = tip.ID
	o.storageID = tip.StorageID()
	o.modTime = tip.ModTime()
	o.size = -1
	o.mimeType = ""
	_, o.ext, o.native = tip.FileName()
	if tip.Attributes != nil {
		if tip.Attributes.StorageSize != nil {
			o.size = *tip.Attributes.StorageSize
		}
		o.mimeType = tip.Attributes.MimeType
	}
}

// finalize sets the metadata after a change to the item o.id
//
// tip is the version the API returned, if any. This isn't always complete
// in which case the version is read again.
func (o *Object) finalize(ctx context.Context, tip *api.Resource) (err error) {
	if tip == nil || tip.StorageID() == "" || tip.Attributes == nil || tip.Attributes.StorageSize == nil {
		tip, err = o.fs.getTip(ctx, o.id)
		if err != nil {
			return fmt.Errorf("failed to read new version: %w", err)
		}
	}
	o.setMetaData(o.id, tip)
	return nil
}

// readMetaData gets the metadata if it hasn't already been fetched
//
// it also sets the info
func (o *Object) readMetaData(ctx context.Context) (err error) {
	if o.hasMetaData {
		return nil
	}
	leaf, directoryID, err := o.fs.dirCache.FindPath(ctx, o.remote, false)
	if err != nil {
		if err == fs.ErrorDirNotFound {
			return fs.ErrorObjectNotFound
		}
		return err
	}
	info, tip, err := o.fs.findFile(ctx, directoryID, leaf)
	if err != nil {
		return err
	}
	o.setMetaData(info.ID, tip)
	return nil
}

// objectPath returns the OSS path for a storage URN
func objectPath(storageID string) (string, error) {
	bucketAndKey, ok := strings.CutPrefix(storageID, storagePrefix)
	bucket, key, found := strings.Cut(bucketAndKey, "/")
	if !ok || !found || bucket == "" || key == "" {
		return "", fmt.Errorf("can't parse storage ID %q", storageID)
	}
	return "/oss/v2/buckets/" + url.QueryEscape(bucket) + "/objects/" + url.QueryEscape(key), nil
}

// getDownload gets a signed URL to download the data from and its hash
func (o *Object) getDownload(ctx context.Context) (*api.SignedDownload, error) {
	ossPath, err := objectPath(o.storageID)
	if err != nil {
		return nil, err
	}
	var result api.SignedDownload
	// Without this we would get one URL per chunk shortly after an upload
	params := url.Values{"public-resource-fallback": {"true"}}
	err = o.fs.call(ctx, "GET", ossPath+"/signeds3download", params, nil, &result)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// Open an object for read
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (in io.ReadCloser, err error) {
	if o.storageID == "" {
		return nil, fserrors.NoRetryError(errors.New("can't download - file has no data in storage"))
	}
	download, err := o.getDownload(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get download URL: %w", err)
	}
	if download.URL == "" {
		return nil, fmt.Errorf("no download URL returned: status %q", download.Status)
	}
	fs.FixRangeOption(options, o.Size())
	opts := rest.Opts{
		Method:  "GET",
		RootURL: download.URL,
		Options: options,
	}
	var resp *http.Response
	err = o.fs.pacer.Call(func() (bool, error) {
		resp, err = o.fs.s3.Call(ctx, &opts)
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// Update the object with the contents of the io.Reader, modTime and size
//
// If existing is set then it updates the object rather than creating a new one.
//
// The new object may have been created if an error is returned.
func (o *Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	return o.upload(ctx, in, src, options...)
}

// Remove an object
func (o *Object) Remove(ctx context.Context) error {
	// Files are deleted by adding a special version
	request := api.NewDocument(api.Resource{
		Type:       api.TypeVersions,
		Attributes: &api.Attributes{Extension: api.NewExtension(api.VersionTypeDeleted)},
		Relationships: &api.Relationships{
			Item: api.NewRelationship(api.TypeItems, getURN(o.id)),
		},
	})
	projectID, _ := splitID(o.id)
	return o.fs.call(ctx, "POST", collectionPath(projectID, api.TypeVersions), nil, request, &api.Document{})
}

// Check the interfaces are satisfied
var (
	_ fs.Fs              = (*Fs)(nil)
	_ fs.Purger          = (*Fs)(nil)
	_ fs.PutStreamer     = (*Fs)(nil)
	_ fs.Copier          = (*Fs)(nil)
	_ fs.Mover           = (*Fs)(nil)
	_ fs.DirMover        = (*Fs)(nil)
	_ fs.DirCacheFlusher = (*Fs)(nil)
	_ fs.ListPer         = (*Fs)(nil)
	_ fs.OpenChunkWriter = (*Fs)(nil)
	_ fs.Object          = (*Object)(nil)
	_ fs.MimeTyper       = (*Object)(nil)
	_ fs.IDer            = (*Object)(nil)
)
