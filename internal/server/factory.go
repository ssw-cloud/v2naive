package server

import (
	"fmt"

	"github.com/ssw-cloud/v2naive/internal/caddyproc"
	"github.com/ssw-cloud/v2naive/internal/conf"
	"github.com/ssw-cloud/v2naive/internal/limiter"
	panel "github.com/ssw-cloud/v2naive/internal/panel"
	"github.com/ssw-cloud/v2naive/internal/proxy"
)

func New(node *panel.NodeInfo, users []panel.UserInfo, alive map[int]int, runtime conf.RuntimeConfig, opts limiter.Options) (Server, error) {
	switch runtime.EngineName() {
	case conf.EngineLegacy:
		return proxy.NewWithOptions(node, users, alive, opts), nil
	case conf.EngineCaddy:
		return caddyproc.NewWithOptions(node, users, alive, runtime, opts), nil
	default:
		return nil, fmt.Errorf("unsupported runtime engine: %s", runtime.Engine)
	}
}
