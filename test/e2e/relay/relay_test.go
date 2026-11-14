package relay

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net"
	"path/filepath"
	"strings"
	"testing"
)

func TestRelayCarriesConnectionsToItsTarget(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = backend.Close() }()
	go func() {
		for {
			conn, err := backend.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				data, _ := io.ReadAll(conn)
				_, _ = conn.Write([]byte(strings.ToUpper(string(data))))
			}()
		}
	}()
	r := New(t)

	// Before the target is known a connection just ends.
	early, err := net.Dial("tcp", r.Addr())
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(early); len(data) != 0 {
		t.Errorf("a connection before To got %q", data)
	}
	_ = early.Close()

	r.To(backend.Addr().String())
	conn, err := net.Dial("tcp", r.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if data, err := io.ReadAll(conn); err != nil || string(data) != "HELLO" {
		t.Errorf("through the relay: %q, %v", data, err)
	}
}

// No end-to-end test may find a free port by listening and closing: between
// the close and the bind of the process it is meant for, anything can take
// it, and the suite fails for no reason of its own. A test that must name
// an address early holds it with a Relay; so this package is the only place
// under test/e2e that listens. (The fakes are httptest servers, which never
// release their port.)
func TestOnlyTheRelayListens(t *testing.T) {
	root := ".." // test/e2e
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || filepath.Dir(path) == filepath.Join(root, "relay") {
			return nil
		}
		// Every file, whatever its build tags: the parser ignores them.
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "net" && strings.HasPrefix(sel.Sel.Name, "Listen") {
				t.Errorf("%s: net.%s outside the relay package: a port probed here can be taken before it is used; hold it with relay.New",
					fset.Position(sel.Pos()), sel.Sel.Name)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
