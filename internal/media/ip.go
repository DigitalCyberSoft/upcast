package media

import (
	"fmt"
	"net"

	"github.com/DigitalCyberSoft/upcast/internal/log"
)

// GetIPSet lists the IPv4 addresses other devices may reach this computer by.
func GetIPSet() []string {
	cards, err := net.Interfaces()
	if err != nil {
		log.Errorf(loaderNS, "network cards: %v", err)
	}
	var ips []string
	for _, card := range cards {
		if card.Flags&net.FlagUp == 0 || card.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := card.Addrs()
		if err != nil {
			log.Errorf(loaderNS, "addresses of %s: %v", card.Name, err)
		}
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
				ips = append(ips, n.IP.String())
			}
		}
	}
	return ips
}

// IPCheckURLs are the pages a device loads to find out which of the addresses it reaches.
func IPCheckURLs(ips []string, castPort int) []string {
	urls := make([]string, len(ips))
	for i, ip := range ips {
		urls[i] = fmt.Sprintf("http://%s:%d/ip-check", ip, castPort)
	}
	return urls
}
