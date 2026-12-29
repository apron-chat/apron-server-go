// Package settings is ext:settings (apron's extensions/ext_settings.md,
// package apron/ext/settings) as an aprond extension: it lists the
// server-wide settings a client offers controls by in the server frame's
// ext.settings, today the most top-level private rooms one user may be in
// (aprond.Config.MaxPrivateRooms), where the server bounds them. Read
// cursors are kept, so read_cursors is absent. It is one of aprond's
// defaults (package aprond/ext).
package settings

import (
	settingsext "github.com/apron-chat/apron-server-go/apron/ext/settings"
	"github.com/apron-chat/apron-server-go/aprond"
)

// Extension is ext:settings.
type Extension struct{}

// Name is ext:settings' key.
func (*Extension) Name() string { return settingsext.Key }

// Init advertises the settings, to every connection, where there are any
// to tell: on a server without a bound of private rooms, none.
func (*Extension) Init(r *aprond.Registrar) error {
	if limit := r.Config().MaxPrivateRooms; limit > 0 {
		return r.AdvertisePublic(settingsext.Ext{PrivateRooms: limit})
	}
	return nil
}
