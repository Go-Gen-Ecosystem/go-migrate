// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
	"github.com/go-gen-ecosystem/go-migrate/rqlite"
	"github.com/spf13/cobra"
)

type rqliteBasicAuth struct{ user, password string }

func (auth rqliteBasicAuth) RoundTrip(request *http.Request) (*http.Response, error) {
	signed := request.Clone(request.Context())
	signed.SetBasicAuth(auth.user, auth.password)
	return http.DefaultTransport.RoundTrip(signed)
}

func openRQLiteClient(db config.Database, lookup func(string) (string, bool)) (*rqlite.Client, rqlite.Target, error) {
	if !strings.EqualFold(db.Driver, config.RQLiteDriver) || lookup == nil ||
		db.Host != "" || db.Port != 0 || db.Name != "" || db.Cluster != "" || db.SSLMode != "" ||
		len(db.Params) != 0 || db.MaxOpenConns != 0 || db.ConnectTimeout != 0 ||
		(db.User == "") != (db.Password == "") || strings.Contains(db.User, ":") {
		return nil, rqlite.Target{}, config.ErrRQLiteConfig
	}
	deployment, _ := lookup(config.EnvRQLiteDeploymentID)
	generation, _ := lookup(config.EnvRQLiteRestoreGeneration)
	target := rqlite.Target{DeploymentID: deployment, RestoreGeneration: generation}
	if err := target.Validate(); err != nil {
		return nil, rqlite.Target{}, errors.Join(config.ErrRQLiteConfig, err)
	}
	endpoint := db.DSN
	if scheme, authority, ok := strings.Cut(endpoint, "://"); ok && strings.EqualFold(scheme, config.RQLiteDriver) {
		endpoint = "https://" + authority
	}
	var transport *http.Client
	if db.User != "" {
		transport = &http.Client{Transport: rqliteBasicAuth{db.User, db.Password}}
	}
	client, err := rqlite.NewClient(endpoint, transport)
	if err != nil {
		return nil, rqlite.Target{}, errors.Join(config.ErrRQLiteConfig, err)
	}
	return client, target, nil
}

type rqliteTargetAction func(*cobra.Command, *rqlite.Client, rqlite.Target, *printer) error

func newRQLiteTargetCmd(g *globals) *cobra.Command {
	root := &cobra.Command{Use: "rqlite-target", Short: "Manage the operator's rqlite restore binding"}
	command := func(name, description string, action rqliteTargetAction) *cobra.Command {
		return &cobra.Command{Use: name, Short: description, Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				if !g.json() && !strings.EqualFold(g.output, "text") {
					return fmt.Errorf("rqlite-target supports text and json output: %w", migrate.ErrInvalidArgument)
				}
				cfg, err := g.loadConfig(config.ForDatabase)
				if err != nil {
					return err
				}
				client, target, err := openRQLiteClient(cfg.Database, g.getenv)
				if err != nil {
					return err
				}
				return action(cmd, client, target, newPrinter(cmd, g))
			},
		}
	}
	bindingAction := func(action func(*rqlite.Client, context.Context, rqlite.Target) (rqlite.Binding, error)) rqliteTargetAction {
		return func(cmd *cobra.Command, c *rqlite.Client, t rqlite.Target, p *printer) error {
			return p.emitRQLiteBinding(action(c, cmd.Context(), t))
		}
	}
	var previous, expected string
	rotate := command("rebind", "Preview or apply the reviewed generation change after restore",
		func(cmd *cobra.Command, c *rqlite.Client, target rqlite.Target, p *printer) error {
			ctx, execute := cmd.Context(), cmd.Flags().Changed("expect-plan")
			old := target
			old.RestoreGeneration = previous
			if old.Validate() != nil || old == target || execute && !operatorPlanID.MatchString(expected) {
				return migrate.ErrInvalidArgument
			}
			binding, err := c.InspectBinding(ctx, old)
			if err != nil {
				return err
			}
			planID := fieldhash.Sum("go-migrate/rqlite/rotate/v1", binding.Endpoint, old.DeploymentID, old.RestoreGeneration, binding.Instance, strconv.FormatInt(binding.Revision, 10), target.RestoreGeneration)
			if execute {
				if expected != planID {
					return migrate.ErrPlanChanged
				}
				return p.emitRQLiteBinding(c.Rebind(ctx, binding, target))
			}
			review := struct {
				PlanID        string            `json:"plan_id"`
				Current       rqliteBindingJSON `json:"current"`
				NewGeneration string            `json:"new_generation"`
			}{planID, describeRQLiteBinding(binding), target.RestoreGeneration}
			p.emit(review, func() {
				p.printRQLiteBinding(review.Current)
				p.printf("New restore generation: %s\nPlan ID: %s\n", review.NewGeneration, review.PlanID)
			})
			return p.result(nil)
		})
	rotate.Flags().StringVar(&previous, "from-generation", "", "generation present in the restored backup")
	rotate.Flags().StringVar(&expected, "expect-plan", "", "apply only this reviewed rebind plan")
	_ = rotate.MarkFlagRequired("from-generation")
	root.AddCommand(command("enroll", "Enroll the initial target binding", bindingAction((*rqlite.Client).Enroll)),
		command("inspect", "Check the externally configured generation", bindingAction((*rqlite.Client).InspectBinding)), rotate)
	return root
}

func (p *printer) emitRQLiteBinding(binding rqlite.Binding, err error) error {
	if err != nil {
		return err
	}
	data := describeRQLiteBinding(binding)
	p.emit(data, func() { p.printRQLiteBinding(data) })
	return p.result(nil)
}

func (p *printer) printRQLiteBinding(b rqliteBindingJSON) {
	p.printf("Target: %s | Deployment: %s | Restore generation: %s\n", b.Endpoint, b.DeploymentID, b.RestoreGeneration)
	p.printf("Binding instance: %s | Binding revision: %d\n", b.Instance, b.BindingRevision)
}
