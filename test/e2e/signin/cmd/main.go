// Command signin signs a Dex password user in to a running ghmirror and
// prints a clone credential on stdout. `mise run e2e:k8s` uses it through
// port-forwards:
//
//	go run ./test/e2e/signin/cmd -public http://127.0.0.1:18080 \
//	  -email ada@example.com -password password \
//	  -resolve dex.ghmirror.svc.cluster.local:5556=127.0.0.1:15556
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/justin13888/ghmirror/test/e2e/signin"
)

func main() {
	public := flag.String("public", "", "ghmirror's public URL")
	email := flag.String("email", "", "the Dex user's email")
	password := flag.String("password", "", "the Dex user's password")
	resolve := map[string]string{}
	flag.Func("resolve", "dial `host:port=address` instead of host:port (repeatable)", func(v string) error {
		from, to, ok := strings.Cut(v, "=")
		if !ok {
			return fmt.Errorf("want host:port=address, got %q", v)
		}
		resolve[from] = to
		return nil
	})
	flag.Parse()
	if err := run(*public, *email, *password, resolve); err != nil {
		fmt.Fprintln(os.Stderr, "signin:", err)
		os.Exit(1)
	}
}

func run(public, email, password string, resolve map[string]string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := signin.Anonymous(ctx, public); err != nil {
		return err
	}
	client, err := signin.NewClient(resolve)
	if err != nil {
		return err
	}
	flow := signin.Flow{Client: client, PublicURL: public, Email: email, Password: password}
	if err := flow.SignIn(ctx); err != nil {
		return err
	}
	cred, err := flow.Credential(ctx)
	if err != nil {
		return err
	}
	fmt.Println(cred)
	return nil
}
