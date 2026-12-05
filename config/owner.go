package config

import (
	"embed"
	"errors"
	"io/fs"
	"regexp"
	"strings"
)

// These files are captured by the Go compiler. The running bridge never
// consults editable files or the permissions API to determine its owner.
//
//go:embed owner_id.default owner_id.*
var ownerBuildFiles embed.FS

var wechatUserID = regexp.MustCompile(`^[A-Za-z0-9_-]+@im\.wechat$`)

var ownerUserID = compiledOwnerID(ownerBuildFiles)

func compiledOwnerID(files fs.ReadFileFS) string {
	data, err := files.ReadFile("owner_id.local")
	if errors.Is(err, fs.ErrNotExist) {
		data, err = files.ReadFile("owner_id.default")
	}
	id := strings.TrimSpace(string(data))
	if err != nil || !wechatUserID.MatchString(id) {
		panic("WeClaw build requires exactly one valid owner WeChat user ID")
	}
	return id
}

// IsOwner checks the full sender ID against the single owner of this build.
func IsOwner(userID string) bool {
	return userID == ownerUserID
}

// OwnerUserIDs returns a fresh slice for read-only administrative displays.
func OwnerUserIDs() []string {
	return []string{ownerUserID}
}
