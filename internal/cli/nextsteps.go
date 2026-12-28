package cli

import (
	"fmt"
	"strings"
)

// docs is the documentation site the generated project is pointed at.
const docs = "https://alexgalhardo.github.io/vukem/docs"

// nextSteps is the handover: every step a new project needs before it is
// deployed, each with the page that explains it. The README lists every
// documentation section; this list is the order to read them in.
func nextSteps(name, desc, kind string, o standardsOpts, pm jsPM, hasLockfile bool) string {
	type step struct{ do, doc string }

	steps := []step{
		{"cd " + name, ""},
		{"read .env: APP_KEY is set; APP_URL, the database and mail live here", docs + "/configuration"},
	}

	if kind != "minimal" {
		steps = append(steps,
			step{
				"pick a database: SQLite is the default, and PostgreSQL, MySQL or MongoDB\n" +
					"     need their driver in bootstrap/app.go",
				docs + "/database/overview",
			},
			step{"apply the migrations: vukem migrate", docs + "/database/migrations"},
		)
	}

	steps = append(steps,
		step{"run the tests: go test ./...", docs + "/testing/overview"},
		step{
			"set MAIL_MAILER and MAIL_FROM, or verification and password reset\n     emails have nowhere to go",
			docs + "/digging-deeper/mail",
		},
	)

	if o.docker {
		compose := "or run the whole stack with the mail catcher: docker compose up --build"

		// The image's assets stage installs the tracked lockfile, so there
		// has to be one: --no-install, or a package manager this machine
		// does not have, leaves the project without it and the build stops
		// on the first stage.
		if kind != "api" && !hasLockfile {
			compose = "or run the whole stack with the mail catcher: " + pm.install() + " first,\n" +
				"     because the image installs from the lockfile and this project has\n" +
				"     none yet, then docker compose up --build"
		}

		steps = append(steps, step{compose, docs + "/deployment/docker-and-railway"})
	}

	steps = append(steps,
		step{"start the app: vukem serve, then open http://localhost:3000", docs + "/cli/overview"},
		step{"deploy the Dockerfile, or vukem build for a single binary", docs + "/deployment/docker-and-railway"},
	)

	var b strings.Builder

	fmt.Fprintf(&b, "\nCreated %s (%s). Next:\n\n", name, desc)

	for i, s := range steps {
		fmt.Fprintf(&b, "  %d. %s\n", i+1, s.do)

		if s.doc != "" {
			fmt.Fprintf(&b, "     %s\n", s.doc)
		}
	}

	fmt.Fprintf(&b, "\nEvery documentation section is linked from README.md: %s\n", docs)

	if !o.standards || o.license == "" || !o.ci || o.deploy == "" || !o.docker {
		fmt.Fprint(&b, "Project standards you did not ask for: vukem help new lists --standards,\n"+
			"--license, --ci, --deploy and --docker.\n")
	}

	b.WriteByte('\n')

	return b.String()
}
