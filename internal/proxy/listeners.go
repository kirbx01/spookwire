package proxy

import (
	"fmt"
	"net"
)

// ListenerPair binds the proxy and admin listeners independently.
type ListenerPair struct {
	Proxy net.Listener
	Admin net.Listener
}

// Listen opens both configured listener addresses. If the admin listener
// cannot start, the already-open proxy listener is closed before returning.
func Listen(proxyAddress, adminAddress string) (*ListenerPair, error) {
	proxyLn, err := net.Listen("tcp", proxyAddress)
	if err != nil {
		return nil, fmt.Errorf("listen on proxy address %s: %w", proxyAddress, err)
	}
	adminLn, err := net.Listen("tcp", adminAddress)
	if err != nil {
		_ = proxyLn.Close()
		return nil, fmt.Errorf("listen on admin address %s: %w", adminAddress, err)
	}
	return &ListenerPair{Proxy: proxyLn, Admin: adminLn}, nil
}

func (p *ListenerPair) Close() {
	if p == nil {
		return
	}
	if p.Proxy != nil {
		_ = p.Proxy.Close()
	}
	if p.Admin != nil {
		_ = p.Admin.Close()
	}
}
