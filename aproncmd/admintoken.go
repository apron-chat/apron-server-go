package aproncmd

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/apron-chat/apron-server-go/aprond"
)

// adminTokenUser is the account --admin-token-file signs in as.
const adminTokenUser = "admin"

// AdminToken is the extension behind --admin-token-file, for a program
// that runs aprond itself, such as a test harness, a development script,
// or a demo: an account, an admin, which it signs in as with a service
// token ({"scheme": "token"}), issued at each start. The account is a bot
// of this extension's, which Config.Roles makes an admin: AddTo adds both
// to a Config.
//
//	admin := &aproncmd.AdminToken{}
//	admin.AddTo(&config)
//	server, err := aprond.Open(config)
//	// admin.Token signs in as admin.
type AdminToken struct {
	// UserID is the account's user_id; "admin" if empty.
	UserID string
	// File, if set, is where Init writes the token, and a newline, at each
	// start, readable by its owner alone.
	File string
	// Token is the token, set by Init, so once aprond.Open has returned. A
	// bot holds at most ten tokens: each start revokes the oldest once it
	// holds nine.
	Token string
}

// AddTo adds a to config: first among its extensions, and its account to
// those Config.Roles makes admins.
func (a *AdminToken) AddTo(config *aprond.Config) {
	config.Extensions = append([]aprond.Extension{a}, config.Extensions...)
	roles := make(map[string][]string, len(config.Roles)+1)
	for role, holders := range config.Roles {
		roles[role] = slices.Clone(holders)
	}
	roles[aprond.RoleAdmin] = append(roles[aprond.RoleAdmin], a.userID())
	config.Roles = roles
}

func (*AdminToken) Name() string { return "admin-token" }

// Init makes the account, or signs in the one made at an earlier start,
// issues a token, and writes it to File. It fails when Config.Roles does
// not make the account an admin.
func (a *AdminToken) Init(r *aprond.Registrar) error {
	bot, err := r.Bot(a.userID(), aprond.BotOptions{Name: "Admin"})
	if err != nil {
		return err
	}
	if u, _ := r.User(a.userID()); !u.HasRole(aprond.RoleAdmin) {
		return errors.New("Config.Roles does not make " + a.userID() + " an admin, as AdminToken.AddTo does")
	}
	// A bot holds at most ten tokens: each start replaces the oldest.
	tokens := bot.ServiceTokens()
	slices.SortFunc(tokens, func(x, y aprond.ServiceToken) int { return cmp.Compare(x.Created.UnixNano(), y.Created.UnixNano()) })
	for len(tokens) >= 9 {
		if _, err := bot.RevokeToken(r.Context(), tokens[0].ID); err != nil {
			return err
		}
		tokens = tokens[1:]
	}
	name := "AdminToken"
	if a.File != "" {
		name = "--admin-token-file"
	}
	token, err := bot.IssueToken(r.Context(), aprond.ServiceTokenOptions{Name: name})
	if err != nil {
		return err
	}
	a.Token = token.Token
	if a.File == "" {
		return nil
	}
	if err := os.WriteFile(a.File, []byte(token.Token+"\n"), 0o600); err != nil {
		return fmt.Errorf("writing its token: %w", err)
	}
	r.Logger().Info("wrote a token that signs in as "+a.userID(), "file", a.File)
	return nil
}

// userID is the account's user_id.
func (a *AdminToken) userID() string { return cmp.Or(a.UserID, adminTokenUser) }
