package webdav

import (
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

type Addition struct {
	Vendor   string `json:"vendor" type:"select" options:"sharepoint,nextcloud,other" default:"other"`
	Address  string `json:"address" required:"true"`
	Username string `json:"username" required:"true"`
	Password string `json:"password" required:"true"`
	driver.RootPath
	TlsInsecureSkipVerify bool `json:"tls_insecure_skip_verify" default:"false"`
	// ChunkSize is the size of each chunk for Nextcloud chunked uploads.
	// Set to 0 to disable chunked uploading.
	// Default is 10MB which is Nextcloud's default max_chunk_size.
	ChunkSize int64 `json:"chunk_size" type:"number" default:"10485760" help:"Chunk size in bytes for Nextcloud chunked uploads (0 to disable). Default: 10MB"`
}

var config = driver.Config{
	Name:        "WebDav",
	LocalSort:   true,
	OnlyProxy:   true,
	DefaultRoot: "/",
}

func init() {
	op.RegisterDriver(func() driver.Driver {
		return &WebDav{}
	})
}
