package aprond_test

import (
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/ext"
)

// The tests of package aprond run their servers with aprond's defaults.
func init() { aprond.SetTestDefaults(ext.Defaults) }
