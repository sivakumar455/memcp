//go:build site

package main

import (
	"log/slog"
	"net/http"

	"github.com/sivakumar455/memcp/internal/config"
	"github.com/sivakumar455/memcp/internal/daemon"

	extBitbucket "github.com/sivakumar455/memcp/site/extensions/bitbucket"
	extEmail "github.com/sivakumar455/memcp/site/extensions/email"
	extJira "github.com/sivakumar455/memcp/site/extensions/jira"
	extTeams "github.com/sivakumar455/memcp/site/extensions/teams"
)

func init() {
	siteRegisterFn = registerSiteExtensions
	siteWebhookFn = siteWebhookHandler
}

func registerSiteExtensions(d *daemon.Daemon, cfg *config.Config) {
	wcfg := cfg.Daemon.Watchers

	if wcfg.Jira.Enabled {
		w := extJira.NewWatcher(wcfg.Jira, d.TaskStore())
		d.Registry().Register(w)
		d.Scheduler().SetInterval(w.Name(), d.ResolveInterval(wcfg.Jira.Interval))
		slog.Info("Extension registered", "name", "jira")
	}

	if wcfg.Email.Enabled {
		w := extEmail.NewWatcher(wcfg.Email, d.TaskStore())
		d.Registry().Register(w)
		d.Scheduler().SetInterval(w.Name(), d.ResolveInterval(wcfg.Email.Interval))
		slog.Info("Extension registered", "name", "email")
	}

	if wcfg.Teams.Enabled {
		w := extTeams.NewWatcher(wcfg.Teams)
		d.Registry().Register(w)
		d.Scheduler().SetInterval(w.Name(), d.ResolveInterval(wcfg.Teams.Interval))
		slog.Info("Extension registered", "name", "teams")
	}

	if wcfg.Bitbucket.Enabled {
		if wcfg.Bitbucket.Command == "" {
			slog.Warn("Bitbucket watcher enabled but no command configured")
		} else {
			w := extBitbucket.NewWatcher(wcfg.Bitbucket, d.TaskStore())
			d.Registry().Register(w)
			d.Scheduler().SetInterval(w.Name(), d.ResolveInterval(wcfg.Bitbucket.Interval))
			slog.Info("Extension registered", "name", "bitbucket")
		}
	}
}

func siteWebhookHandler(cfg *config.Config, d *daemon.Daemon) http.Handler {
	if !cfg.Daemon.Watchers.Bitbucket.Webhook.Enabled {
		return nil
	}
	return extBitbucket.NewWebhookHandler(
		cfg.Daemon.Watchers.Bitbucket,
		d.Classifier(),
		d.Scheduler(),
		d.TaskStore(),
	)
}
