package helps

import (
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accounting"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func accountingIdentity(auth *cliproxyauth.Auth) (string, string) {
	return accounting.IdentityForAuth(auth)
}
