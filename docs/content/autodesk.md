---
title: "Autodesk"
description: "Rclone docs for Autodesk Docs and Fusion Team"
versionIntroduced: "v1.77"
status: Experimental
---

# {{< icon "fa fa-cube" >}} Autodesk

This backend accesses the files of a project in

- Autodesk Docs - this is part of Autodesk Construction Cloud (ACC), Autodesk
  Forma and BIM 360
- Fusion Team

It uses the [Data Management API](https://aps.autodesk.com/en/docs/data/v2/developers_guide/overview/)
of Autodesk Platform Services (APS).

Paths are specified as `remote:path`

Paths may be as deep as required, e.g. `remote:directory/subdirectory`.

A remote can show all the projects you have access to as top level directories,
e.g. `remote:My Project/directory`, or it can be for a single project, in which
case the paths start inside the project.

## Configuration

### Creating your own app

Rclone does not come with a client ID for Autodesk, so you need to create an app
first:

1. Apps have to be in a developer hub. If you don't have one, get a plan for
   [Autodesk Platform Services](https://www.autodesk.com/products/autodesk-platform-services/overview).
   The free one is enough, but Autodesk asks for a payment method to verify your
   identity. Then create an "APS Developer Hub" at <https://manage.autodesk.com/hubs-list>.
2. Open the hub at <https://aps.autodesk.com/hubs/> and create an application.
3. Choose the type "Desktop, Mobile, Single-Page App". This type has no client
   secret. "Traditional Web App" works too, in which case you need to give rclone
   the client secret as well.
4. Set the Callback URL to `http://localhost:53682/`
5. Make sure the "Data Management API" is enabled in the API access section.
6. Note down the Client ID.

### Giving the app access to Autodesk Docs

Files in Autodesk Docs can only be accessed by apps which an administrator has
added to the account. Without this the hub does not show up when configuring
rclone.

An account administrator needs to open the Account Admin page, choose "Custom
Integrations", add a custom integration, and enter the Client ID from above.

This isn't needed for Fusion Team.

### Creating the remote

Here is an example of how to make a remote called `remote`. First run:

```sh
rclone config
```

This will guide you through an interactive setup process:

```text
No remotes found, make a new one?
n) New remote
s) Set configuration password
q) Quit config
n/s/q> n
name> remote
Type of storage to configure.
Choose a number from below, or type in your own value
[snip]
XX / Autodesk Docs (ACC, Forma, BIM 360) and Fusion Team
   \ (autodesk)
[snip]
Storage> autodesk
Option client_id.
Client ID of your Autodesk Platform Services app.
[snip]
client_id> YOUR_CLIENT_ID
Option client_secret.
[snip]
client_secret>
Option hub_id.
[snip]
hub_id>
Option project_id.
[snip]
project_id>
Edit advanced config?
y) Yes
n) No (default)
y/n> n
Use web browser to automatically authenticate rclone with remote?
 * Say Y if the machine running rclone has a web browser you can use
 * Say N if running rclone on a (remote) machine without web browser access
If not sure try Y. If Y failed, try N.
y) Yes (default)
n) No
y/n> y
Option config_hub_id.
Choose from the hubs
Choose a number from below, or type in your own value of type string.
Press Enter for the default (b.0a1b2c3d).
 1 / My Company
   \ (b.0a1b2c3d)
 2 / My Fusion Team
   \ (a.YnVzaW5lc3M6bXl0ZWFt)
config_hub_id> 1
Option config_project_id.
Choose from the projects
Choose a number from below, or type in your own value of type string.
Press Enter for the default (all).
 1 / All projects, shown as top level directories
   \ (all)
 2 / My Project
   \ (b.4d5e6f7a)
config_project_id> 1
Configuration complete.
```

Leave `hub_id` and `project_id` blank as rclone will let you choose them after
logging in.

Once configured you can then use `rclone` like this,

List the projects

```sh
rclone lsd remote:
```

List the directories in a project

```sh
rclone lsd "remote:My Project"
```

To copy a local directory to a directory called backup in Autodesk Docs

```sh
rclone copy /home/source "remote:My Project/Project Files/backup"
```

The login is valid for 15 days after rclone was last used. After that, run
`rclone config reconnect remote:` to log in again.

### Projects

Projects are found by name. They can't be created, renamed or deleted with rclone.

To use a remote for all projects as if it was for a single one set its ID, e.g.
`rclone lsd remote,project_id=b.4d5e6f7a:`

### The root of a project

In Autodesk Docs the root of the project shows the top level folders you have
access to, e.g. `Project Files`. It isn't possible to create files or folders
there, so use a path like `remote:My Project/Project Files/backup`. Rclone refuses to delete
or move the top level folders.

In Fusion Team files and folders can be created in the root.

### Versions

Uploading a file which exists already adds a new version to it. The old versions
are kept and can be seen on the website. Rclone can only access the latest
version.

Renaming a file in Autodesk Docs adds a new version too.

### Modification times and hashes

Autodesk does not support setting the modification time. The time shown is the
time of the upload of the latest version.

This means that `rclone sync` and `rclone copy` will by default use the size only
to find out if a file has changed. Use `--checksum` to compare SHA-1 hashes
instead. Reading the hash needs an extra API call per file, and Autodesk doesn't
have a hash for every file.

### Restricted filename characters

In addition to the [default restricted characters set](/overview/#restricted-characters)
the following characters are also replaced:

| Character | Value | Replacement |
| --------- |:-----:|:-----------:|
| "         | 0x22  | ＂          |
| $         | 0x24  | ＄          |
| *         | 0x2A  | ＊          |
| :         | 0x3A  | ：          |
| <         | 0x3C  | ＜          |
| >         | 0x3E  | ＞          |
| ?         | 0x3F  | ？          |
| \         | 0x5C  | ＼          |
| `         | 0x60  | ｀          |
| \|        | 0x7C  | ｜          |

File names can also not begin with a space or end with a space or a period. These
only get replaced if they are the first or last character in the name.

Invalid UTF-8 bytes will also be [replaced](/overview/#invalid-utf8),
as they can't be used in JSON strings.

The characters `¢`, `™` and `®` can't be used in names either. Rclone does not
replace these.

### Deleting files

Deleted files and directories can be restored on the website. They can't be
deleted permanently using the API.

<!-- autogenerated options start - DO NOT EDIT - instead edit fs.RegInfo in backend/autodesk/autodesk.go and run make backenddocs to verify --> <!-- markdownlint-disable-line line-length -->
### Standard options

Here are the Standard options specific to autodesk (Autodesk Docs (ACC, Forma, BIM 360) and Fusion Team).

#### --autodesk-client-id

Client ID of your Autodesk Platform Services app.

This is required. Rclone does not come with a client ID for Autodesk so
you need to [create your own](/autodesk/#creating-your-own-app).

Properties:

- Config:      client_id
- Env Var:     RCLONE_AUTODESK_CLIENT_ID
- Type:        string
- Required:    true

#### --autodesk-client-secret

Client Secret of your Autodesk Platform Services app.

Leave blank if the app is of the type "Desktop, Mobile, Single-Page
App", as those don't have a secret.

Properties:

- Config:      client_secret
- Env Var:     RCLONE_AUTODESK_CLIENT_SECRET
- Type:        string
- Required:    false

#### --autodesk-hub-id

ID of the hub (account or team) the project is in.

This starts with "b." for Autodesk Docs and with "a." for Fusion Team.

Properties:

- Config:      hub_id
- Env Var:     RCLONE_AUTODESK_HUB_ID
- Type:        string
- Required:    false

#### --autodesk-project-id

ID of the project to use.

Leave blank to show all the projects in the hub as top level
directories, e.g. "remote:My Project/directory".

This starts with "b." for Autodesk Docs and with "a." for Fusion Team.

Properties:

- Config:      project_id
- Env Var:     RCLONE_AUTODESK_PROJECT_ID
- Type:        string
- Required:    false

### Advanced options

Here are the Advanced options specific to autodesk (Autodesk Docs (ACC, Forma, BIM 360) and Fusion Team).

#### --autodesk-root-folder-id

ID of the folder to use as the root.

Leave blank normally to use the top level of the project. This can only
be used with "project_id".

This looks like "urn:adsk.wipprod:fs.folder:co.XXXXXXXXXXXXXXXX".

Properties:

- Config:      root_folder_id
- Env Var:     RCLONE_AUTODESK_ROOT_FOLDER_ID
- Type:        string
- Required:    false

#### --autodesk-chunk-size

Chunk size to use for uploading.

All files are uploaded in chunks of this size. It must be at least 5 MiB.
It is increased automatically for very large files to stay below the
limit of 10,000 chunks.

Note that "--autodesk-upload-concurrency" chunks of this size are
buffered in memory per transfer.

Properties:

- Config:      chunk_size
- Env Var:     RCLONE_AUTODESK_CHUNK_SIZE
- Type:        SizeSuffix
- Default:     8Mi

#### --autodesk-upload-concurrency

Concurrency for chunked uploads.

Properties:

- Config:      upload_concurrency
- Env Var:     RCLONE_AUTODESK_UPLOAD_CONCURRENCY
- Type:        int
- Default:     4

#### --autodesk-endpoint

Endpoint of the Autodesk Platform Services API.

Leave blank normally.

Properties:

- Config:      endpoint
- Env Var:     RCLONE_AUTODESK_ENDPOINT
- Type:        string
- Default:     "https://developer.api.autodesk.com"

#### --autodesk-encoding

The encoding for the backend.

See the [encoding section in the overview](/overview/#encoding) for more info.

Properties:

- Config:      encoding
- Env Var:     RCLONE_AUTODESK_ENCODING
- Type:        Encoding
- Default:     Slash,LtGt,DoubleQuote,BackQuote,Dollar,Colon,Question,Asterisk,Pipe,BackSlash,Del,Ctl,LeftSpace,RightSpace,RightPeriod,InvalidUtf8,Dot

#### --autodesk-token

OAuth Access Token as a JSON blob.

Properties:

- Config:      token
- Env Var:     RCLONE_AUTODESK_TOKEN
- Type:        string
- Required:    false

#### --autodesk-auth-url

Auth server URL.

Leave blank to use the provider defaults.

Properties:

- Config:      auth_url
- Env Var:     RCLONE_AUTODESK_AUTH_URL
- Type:        string
- Required:    false

#### --autodesk-token-url

Token server url.

Leave blank to use the provider defaults.

Properties:

- Config:      token_url
- Env Var:     RCLONE_AUTODESK_TOKEN_URL
- Type:        string
- Required:    false

#### --autodesk-client-credentials

Use client credentials OAuth flow.

This will use the OAUTH2 client Credentials Flow as described in RFC 6749.

Note that this option is NOT supported by all backends.

Properties:

- Config:      client_credentials
- Env Var:     RCLONE_AUTODESK_CLIENT_CREDENTIALS
- Type:        bool
- Default:     false

#### --autodesk-description

Description of the remote.

Properties:

- Config:      description
- Env Var:     RCLONE_AUTODESK_DESCRIPTION
- Type:        string
- Required:    false

<!-- autogenerated options stop -->

## Limitations

References between files (Xrefs, linked models, the parts of a Fusion assembly)
are not read or written. Use the Autodesk applications to upload files which
depend on these.

Server-side copies, and moving files or directories into another directory, only
work in Autodesk Docs and only within the same project. In Fusion Team moving
uploaded files into another directory downloads them and uploads them again,
which loses their versions.

### File sizes in Fusion Team

Autodesk reports a wrong size for some of the files in Fusion Team. Rclone reads
the real size from the storage, which needs an extra API call per file.

### Files made by Fusion

Designs, drawings and electronics files have no extension in Fusion. Rclone adds
it, so the design `Case` is shown as `Case.f3d`.

Fusion allows several files with the same name in a folder. Rclone only copies
one of these and logs a notice for the others, so rename them in Fusion first.

Rclone can download, rename and delete these files but refuses to overwrite them
or to move them into another directory, as their versions and references would
get lost. Uploading a `.f3d` file stores it as a plain file.

Items without a file behind them, such as data sets, are listed but can't be
downloaded. They are skipped when copying.

The `Plans` folder of BIM 360 projects is read only for rclone.

Folders which enforce a naming standard refuse files with other names.

File names can't be longer than 255 characters.
