// Package api has type definitions for the Autodesk Data Management and
// Object Storage Service (OSS) APIs
package api

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Resource types used by the Data Management API
const (
	TypeHubs     = "hubs"
	TypeProjects = "projects"
	TypeFolders  = "folders"
	TypeItems    = "items"
	TypeVersions = "versions"
	TypeObjects  = "objects"
)

// VersionTypeDeleted is the extension type of the version which marks an
// item as deleted
const VersionTypeDeleted = "versions:autodesk.core:Deleted"

// Error is returned from the Autodesk APIs when things go wrong.
//
// The Data Management API returns a list of errors, the gateway returns
// developerMessage and OSS returns reason.
type Error struct {
	StatusCode int    `json:"-"`
	Status     string `json:"-"`
	Errors     []struct {
		Status string `json:"status"`
		Code   string `json:"code"`
		Title  string `json:"title"`
		Detail string `json:"detail"`
	} `json:"errors"`
	DeveloperMessage string `json:"developerMessage"`
	ErrorCode        string `json:"errorCode"`
	Reason           string `json:"reason"`
}

// Error returns a string for the error and satisfies the error interface
func (e *Error) Error() string {
	var out []string
	for _, err := range e.Errors {
		text := err.Detail
		if text == "" {
			text = err.Title
		}
		if err.Code != "" {
			text = err.Code + ": " + text
		}
		out = append(out, text)
	}
	if e.DeveloperMessage != "" {
		out = append(out, strings.TrimSpace(e.ErrorCode+" "+e.DeveloperMessage))
	}
	if e.Reason != "" {
		out = append(out, e.Reason)
	}
	return strings.TrimSuffix(fmt.Sprintf("HTTP error %d (%s): %s", e.StatusCode, e.Status, strings.Join(out, ", ")), ": ")
}

// Check Error satisfies the error interface
var _ error = (*Error)(nil)

// Version is the JSON:API version header
type Version struct {
	Version string `json:"version"`
}

// ResourceID identifies a resource
type ResourceID struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// Relationship is a link to exactly one other resource
type Relationship struct {
	Data *ResourceID `json:"data,omitempty"`
}

// NewRelationship makes a Relationship to the resource given
func NewRelationship(resourceType, id string) *Relationship {
	return &Relationship{Data: &ResourceID{Type: resourceType, ID: id}}
}

// Relationships are the relationships rclone needs to know about
type Relationships struct {
	Tip        *Relationship `json:"tip,omitempty"`
	Parent     *Relationship `json:"parent,omitempty"`
	Item       *Relationship `json:"item,omitempty"`
	Storage    *Relationship `json:"storage,omitempty"`
	Target     *Relationship `json:"target,omitempty"`
	RootFolder *Relationship `json:"rootFolder,omitempty"`
}

// Extension describes the schema of a resource
type Extension struct {
	Type    string `json:"type"`
	Version string `json:"version"`
}

// NewExtension makes a version 1.0 Extension of the type given
func NewExtension(extensionType string) *Extension {
	return &Extension{Type: extensionType, Version: "1.0"}
}

// Attributes of a hub, project, folder, item or version
type Attributes struct {
	Name             string     `json:"name,omitempty"`
	DisplayName      string     `json:"displayName,omitempty"`
	CreateTime       *time.Time `json:"createTime,omitempty"`
	LastModifiedTime *time.Time `json:"lastModifiedTime,omitempty"`
	StorageSize      *int64     `json:"storageSize,omitempty"`
	MimeType         string     `json:"mimeType,omitempty"`
	Hidden           *bool      `json:"hidden,omitempty"`
	Extension        *Extension `json:"extension,omitempty"`
}

// Resource is a hub, project, folder, item, version or storage object
type Resource struct {
	Type          string         `json:"type"`
	ID            string         `json:"id,omitempty"`
	Attributes    *Attributes    `json:"attributes,omitempty"`
	Relationships *Relationships `json:"relationships,omitempty"`
}

// Name returns the file name of the resource or "" if not known
func (r *Resource) Name() string {
	if r.Attributes == nil {
		return ""
	}
	if r.Attributes.Name != "" {
		return r.Attributes.Name
	}
	return r.Attributes.DisplayName
}

// uuidName matches the internal file names Fusion uses
var uuidName = regexp.MustCompile(`(?i)^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}(\.[^.]+)$`)

// FileName returns the file name of a version or "" if not known
//
// Fusion gives files an internal name like
// "01234567-89ab-cdef-0123-456789abcdef.f3d" and keeps the name the user
// sees in DisplayName, without the extension for designs.
//
// If the name is an internal one then ext is its extension. If that isn't
// part of DisplayName then added is set. This is the case for the files
// made by Fusion itself.
func (r *Resource) FileName() (name, ext string, added bool) {
	name = r.Name()
	match := uuidName.FindStringSubmatch(name)
	if match == nil || r.Attributes.DisplayName == "" {
		return name, "", false
	}
	name, ext = r.Attributes.DisplayName, match[2]
	if !strings.HasSuffix(strings.ToLower(name), strings.ToLower(ext)) {
		name += ext
		added = true
	}
	return name, ext, added
}

// IsHidden returns whether the resource has been deleted
func (r *Resource) IsHidden() bool {
	return r.Attributes != nil && r.Attributes.Hidden != nil && *r.Attributes.Hidden
}

// ModTime returns the best modification time for the resource
func (r *Resource) ModTime() (t time.Time) {
	if r.Attributes == nil {
		return t
	}
	if r.Attributes.LastModifiedTime != nil {
		return *r.Attributes.LastModifiedTime
	}
	if r.Attributes.CreateTime != nil {
		return *r.Attributes.CreateTime
	}
	return t
}

// StorageID returns the URN of the OSS object holding the data of a
// version, or "" if it hasn't got one
func (r *Resource) StorageID() string {
	if r.Relationships == nil || r.Relationships.Storage == nil || r.Relationships.Storage.Data == nil {
		return ""
	}
	return r.Relationships.Storage.Data.ID
}

// TipID returns the ID of the latest version of an item
func (r *Resource) TipID() string {
	if r.Relationships == nil || r.Relationships.Tip == nil || r.Relationships.Tip.Data == nil {
		return ""
	}
	return r.Relationships.Tip.Data.ID
}

// Document is a request or a response with a single resource
type Document struct {
	JSONAPI  Version    `json:"jsonapi"`
	Data     Resource   `json:"data"`
	Included []Resource `json:"included,omitempty"`
}

// NewDocument makes a Document ready for sending
func NewDocument(data Resource, included ...Resource) *Document {
	return &Document{
		JSONAPI:  Version{Version: "1.0"},
		Data:     data,
		Included: included,
	}
}

// Link is a hyperlink
type Link struct {
	Href string `json:"href"`
}

// List is a response with a page of resources
type List struct {
	Data     []Resource `json:"data"`
	Included []Resource `json:"included"`
	Links    struct {
		Next *Link `json:"next"`
	} `json:"links"`
}

// SignedUpload is returned when asking for URLs to upload parts to
type SignedUpload struct {
	UploadKey string   `json:"uploadKey"`
	URLs      []string `json:"urls"`
}

// CompleteUpload is sent to finish an upload
type CompleteUpload struct {
	UploadKey string `json:"uploadKey"`
	Size      int64  `json:"size"`
}

// CompleteUploadResponse is returned when finishing an upload
//
// This can report a failure with a 200 response. In that case Status and
// Reason are set and Size is an object rather than an integer.
type CompleteUploadResponse struct {
	ObjectID string `json:"objectId"`
	Status   string `json:"status"`
	Reason   string `json:"reason"`
	Size     any    `json:"size"`
}

// OK returns whether the upload was completed
func (r *CompleteUploadResponse) OK() bool {
	_, isNumber := r.Size.(float64)
	return isNumber
}

// SignedDownload is returned when asking for a URL to download from
type SignedDownload struct {
	Status string `json:"status"`
	URL    string `json:"url"`
	Size   int64  `json:"size"`
	SHA1   string `json:"sha1"`
}
