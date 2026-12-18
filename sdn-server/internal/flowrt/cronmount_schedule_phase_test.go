package flowrt

import (
	"github.com/spacedatanetwork/sdn-server/plugins"
)

var _ plugins.CronFirstRunDelayer = (*ServiceFlow)(nil)
