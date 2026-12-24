package agent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
	"github.com/jonaz/tunnelssh/pkg/wsdial"
	"github.com/sirupsen/logrus"
	"github.com/urfave/cli/v2"
)

type Agent struct {
	Master string
	ID     string
	Target string
	wg     *sync.WaitGroup
}

func NewAgentFromContext(c *cli.Context) *Agent {
	m := &Agent{
		Master: c.String("master"),
		ID:     c.String("id"),
		Target: c.String("target"),
		wg:     &sync.WaitGroup{},
	}

	if m.ID == "" && c.String("id-file") != "" {
		id, err := os.ReadFile(c.String("id-file"))
		if err != nil {
			logrus.Fatalf("error reading id-file: %s", err)
		}
		m.ID = string(bytes.TrimSpace(bytes.Trim(id, "\x00")))
	}
	return m
}

// dialTimeout is how long each attempt to connect to the master may take.
const dialTimeout = 10 * time.Second

// retryDelay is how long Run waits before reconnecting to the master.
var retryDelay = 5 * time.Second

func (a *Agent) Run(pCtx context.Context) error {
	for {
		err := a.run(pCtx)
		if err != nil {
			logrus.Error(err)
		}
		if pCtx.Err() != nil {
			return pCtx.Err()
		}
		select {
		case <-pCtx.Done():
			return pCtx.Err()
		case <-time.After(retryDelay):
		}
	}
}

func (a *Agent) run(pCtx context.Context) error {
	u := fmt.Sprintf("%s/agent/websocket-v1?id=%s", a.Master, a.ID)
	logrus.Debugf("connecting to websocket: %s", u)
	wsClient, _, err := wsdial.DialAnyTime(pCtx, dialTimeout, u, http.Header{
		"X-IPS": {strings.Join(getLocalIps(), ",")},
	})
	if err != nil {
		return err
	}

	c := websocket.NetConn(context.Background(), wsClient, websocket.MessageBinary)
	defer c.Close()

	sess, err := yamux.Client(c, nil)
	if err != nil {
		return err
	}
	defer sess.Close()

	acceptCh := make(chan net.Conn)
	go func() {
		for {
			conn, err := sess.Accept()
			if err != nil {
				logrus.Errorf("accept error: %s", err)
				close(acceptCh)
				return
			}
			acceptCh <- conn
		}
	}()

	for {
		select {
		case <-pCtx.Done():
			return nil
		case conn, ok := <-acceptCh:
			if !ok {
				return nil
			}
			go func() {
				defer conn.Close()
				ctx1, cancel1 := context.WithTimeout(pCtx, time.Second*10)
				defer cancel1()
				var d net.Dialer
				remote, err := d.DialContext(ctx1, "tcp", a.Target)
				if err != nil {
					logrus.Errorf("error dialing %s: %s", a.Target, err)
					return
				}
				defer remote.Close()

				close := sync.Once{}
				cp := func(dst io.WriteCloser, src io.ReadCloser) {
					// b := buffers.Get()
					// defer buffers.Put(b)
					// io.CopyBuffer(dst, src, b)
					_, err := io.Copy(dst, src)
					if err != nil && !strings.Contains(err.Error(), "use of closed network connection") {
						logrus.Errorf("io.Copy error: %s", err)
					}
					close.Do(func() {
						dst.Close()
						src.Close()
					})
				}
				go cp(conn, remote)
				cp(remote, conn)
			}()
		}
	}
}
func getLocalIps() []string {
	addrs, _ := net.InterfaceAddrs()
	ips := []string{}
	for _, addr := range addrs {
		ips = append(ips, addr.String())
		// ip, ok := addr.(*net.IPNet)
		// if !ok {
		// 	continue
		// }
		// if ip.IP.To4() != nil {
		// 	fmt.Println("IPv4: ", addr)
		// }
	}
	return ips
}
