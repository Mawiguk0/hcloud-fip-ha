// Command mockhcloud serves the Hetzner Cloud API mock for the end-to-end tests. It never talks to Hetzner.
package main

import (
	"flag"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Mawiguk0/hcloud-fip-ha/internal/hetzner/hetznermock"
)

func main() {
	listen := flag.String("listen", ":8080", "listen address")
	token := flag.String("token", "", "accepted API token, empty accepts any")
	servers := flag.String("servers", "", "servers as name=id, comma separated")
	floatingIPs := flag.String("floating-ips", "", "Floating IPs as id=name=address, comma separated")
	label := flag.String("label", "role=ingress", "label key=value set on all Floating IPs")
	actionDelay := flag.Duration("action-delay", 500*time.Millisecond, "time an assignment takes")
	flag.Parse()

	mock := hetznermock.New(*token)
	mock.SetActionDelay(*actionDelay)
	for entry := range strings.SplitSeq(*servers, ",") {
		name, idText, ok := strings.Cut(entry, "=")
		id, err := strconv.ParseInt(idText, 10, 64)
		if !ok || err != nil {
			log.Fatalf("invalid server %q", entry)
		}
		mock.AddServer(name, id)
	}
	key, value, _ := strings.Cut(*label, "=")
	for entry := range strings.SplitSeq(*floatingIPs, ",") {
		parts := strings.SplitN(entry, "=", 3)
		if len(parts) != 3 {
			log.Fatalf("invalid Floating IP %q", entry)
		}
		id, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			log.Fatalf("invalid Floating IP %q", entry)
		}
		mock.AddFloatingIP(id, parts[1], parts[2], map[string]string{key: value}, 0)
	}

	server := &http.Server{Addr: *listen, Handler: mock, ReadHeaderTimeout: 5 * time.Second}
	log.Printf("Hetzner Cloud API mock listening on %s", *listen)
	log.Fatal(server.ListenAndServe())
}
