// Command signin signs a user in to a running ghmirror through its OIDC
// provider and prints a clone credential on stdout. `mise run e2e:k8s` uses
// it through port-forwards; -resolve lets it reach the provider under the
// in-cluster name ghmirror knows it by:
//
//	go run ./test/e2e/signin/cmd -public http://127.0.0.1:18080 \
//	  -resolve fakes.ghmirror.svc.cluster.local:8083=127.0.0.1:18083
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
	email := flag.String("email", "", "email, for a provider with a password form (Dex)")
	password := flag.String("password", "", "password, for a provider with a password form (Dex)")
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
