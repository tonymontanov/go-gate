// Проверка остановки до первого обращения к лениво создаваемым соединениям.
package futures

import (
	"errors"
	"testing"

	gate "github.com/tonymontanov/go-gate/v2"
	"github.com/tonymontanov/go-gate/v2/internal/ws"
)

func TestStreamCloseBeforeFirstWatch(t *testing.T) {
	var parent *gate.Client
	var err error
	parent, err = gate.NewClient(gate.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	var client *Client = parent.Futures().(*Client)
	if err = client.Stream().Close(); err != nil {
		t.Fatal(err)
	}
	if err = client.Stream().Reconnect("test"); !errors.Is(err, ws.ErrConnClosed) {
		t.Fatalf("сокет после Close: %v", err)
	}
}
