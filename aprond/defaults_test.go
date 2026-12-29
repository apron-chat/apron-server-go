package aprond_test

import (
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/ext/account"
	"github.com/apron-chat/apron-server-go/aprond/ext/editors"
	"github.com/apron-chat/apron-server-go/aprond/ext/emoji"
	"github.com/apron-chat/apron-server-go/aprond/ext/settings"
)

// The tests of package aprond run their servers with aprond's defaults
// but federation, which they cannot import.
func init() {
	aprond.SetTestDefaults(
		func() aprond.Extension { return &account.Extension{} },
		func() aprond.Extension { return &editors.Extension{} },
		func() aprond.Extension { return &emoji.Extension{} },
		func() aprond.Extension { return &settings.Extension{} },
	)
}
