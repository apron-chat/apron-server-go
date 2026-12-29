package aprond_test

import (
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/ext/editors"
	"github.com/apron-chat/apron-server-go/aprond/ext/settings"
)

// The tests of package aprond run their servers with aprond's defaults
// that the server once implemented itself, which they cannot import.
func init() {
	aprond.SetTestDefaults(
		func() aprond.Extension { return &editors.Extension{} },
		func() aprond.Extension { return &settings.Extension{} },
	)
}
