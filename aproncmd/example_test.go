package aproncmd_test

import (
	"context"
	"time"

	"github.com/apron-chat/apron-server-go/aproncmd"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/ext"
)

// Uptime is an extension with a setting of its own.
type Uptime struct {
	Settings struct {
		Precision time.Duration `long:"precision" default:"1s" description:"How precisely /uptime answers"`
	}
	started time.Time
}

func (*Uptime) Name() string { return "uptime" }

// Flags makes Uptime an aproncmd.Configurable: aprond reads --uptime.precision,
// or precision in the config file's [uptime] table.
func (u *Uptime) Flags() any { return &u.Settings }

func (u *Uptime) Init(r *aprond.Registrar) error {
	u.started = time.Now()
	r.Command(aprond.Command{
		Name: "uptime", Help: "how long the server has run",
		Run: func(_ context.Context, call *aprond.CommandCall) (map[string]any, error) {
			call.Notice("Up for " + time.Since(u.started).Round(u.Settings.Precision).String())
			return nil, nil
		},
	})
	return nil
}

// A server of your own is aprond with extensions: this is all of its main
// function.
func ExampleMain() {
	aproncmd.Main(&Uptime{})
}

// Stock aprond with an extension of your own, without federation, and with
// its own emoji turned off.
func ExampleMain_defaults() {
	aproncmd.Main(append(ext.DefaultsWithout("remote", "emoji"), &Uptime{})...)
}
