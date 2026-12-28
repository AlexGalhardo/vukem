package cli

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"go/format"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"time"
)

// scaffoldFS holds install:* scaffolds: user-owned code copied into a
// project. Like the starter, .tmpl files are rendered and the rest is
// copied verbatim.
//
//go:embed all:scaffolds
var scaffoldFS embed.FS

var socialProviders = []string{"github", "gitlab", "discord", "google", "microsoft", "linkedin", "apple"}

func installAuth(set *flag.FlagSet) func(context.Context, *Env, []string) error {
	force := set.Bool("force", false, "overwrite existing files")
	socialList := set.String("social", "", "also add social login: "+strings.Join(socialProviders, ","))
	socialOnly := set.String(
		"social-only",
		"",
		"add social login without email, registration or password reset pages: "+strings.Join(socialProviders, ","),
	)
	twoFactor := set.Bool("2fa", false, "also add two-factor authentication (TOTP)")
	passkeys := set.Bool("passkeys", false, "also add passkey (WebAuthn) sign-in")
	localeList := set.String(
		"locales",
		"",
		"message catalogs to write, comma separated (default: the project's, else "+defaultLocale+
			"); "+defaultLocale+" is always written, it is the bundle's fallback",
	)

	return func(ctx context.Context, env *Env, _ []string) error {
		if hasTempl(env) {
			return usagef("install:auth writes html/template pages; templ projects are not supported yet")
		}

		return runInstallAuth(ctx, env, authOpts{
			only:       socialOnlyPassed(set),
			force:      *force,
			socialList: *socialList,
			socialOnly: *socialOnly,
			twoFactor:  *twoFactor,
			passkeys:   *passkeys,
			localeList: *localeList,
		})
	}
}

type authOpts struct {
	only, force, twoFactor, passkeys   bool
	socialList, socialOnly, localeList string
}

func runInstallAuth(ctx context.Context, env *Env, o authOpts) error {
	list := o.socialList
	if o.only {
		list = o.socialOnly
	}

	providers, err := authProviders(o.only, o.socialList, list, o.twoFactor || o.passkeys)
	if err != nil {
		return err
	}

	data, err := authData(env, o.localeList)
	if err != nil {
		return err
	}

	regs, err := installCore(env, data, o.force)
	if err != nil {
		return err
	}

	more, err := installAuthParts(env, data, providers, o)
	if err != nil {
		return err
	}

	regs = append(regs, more...)

	// Social sign-in also stops at the code step once 2FA is installed,
	// whichever of the two came first.
	if exists(env, filepath.Join("routes", "two_factor.go")) {
		if err := applyPatches(env, socialTwoFactorPatch); err != nil {
			return err
		}
	}

	if err := finishInstall(ctx, env, regs); err != nil {
		return err
	}

	fmt.Fprint(env.Stdout, authInstalled())

	if o.twoFactor {
		fmt.Fprint(env.Stdout, "Two-factor authentication: users turn it on at /user/two-factor.\n\n")
	}

	if o.passkeys {
		fmt.Fprint(env.Stdout, "Passkeys: JSON endpoints under /user/passkeys and /passkeys/login; the browser\n"+
			"code is in the vukem docs (authentication.md, Passkeys). APP_URL sets the RP ID and origin.\n\n")
	}

	return nil
}

// authData builds the scaffold data and resolves the message catalogs.
func authData(env *Env, localeList string) (map[string]string, error) {
	requested, err := parseLocales(localeList)
	if err != nil {
		return nil, err
	}

	data, err := scaffoldData(env)
	if err != nil {
		return nil, err
	}

	if err := resolveLocales(env, requested, data); err != nil {
		return nil, err
	}

	return data, nil
}

// installAuthParts installs what the flags ask for on top of the core.
func installAuthParts(env *Env, data map[string]string, providers []string, o authOpts) ([]registration, error) {
	// With --social, --2fa or --passkeys on a project that already has
	// install:auth, add only that part.
	addOn := len(providers) > 0 || o.twoFactor || o.passkeys

	regs, err := installAuthPages(env, data, o.only, addOn, providers, o.force)
	if err != nil {
		return nil, err
	}

	if len(providers) > 0 {
		more, err := installSocial(env, data, providers, o.force)
		if err != nil {
			return nil, err
		}

		regs = append(regs, more...)
	}

	if o.twoFactor {
		more, err := installTwoFactor(env, data, o.force)
		if err != nil {
			return nil, err
		}

		regs = append(regs, more...)
	}

	if o.passkeys {
		more, err := installPasskeys(env, data, o.force)
		if err != nil {
			return nil, err
		}

		regs = append(regs, more...)
	}

	return regs, nil
}

// authProviders parses the social provider list and refuses the flag
// combinations --social-only cannot honor.
func authProviders(only bool, socialList, list string, extras bool) ([]string, error) {
	if only && socialList != "" {
		return nil, usagef("pass --social or --social-only, not both")
	}

	if only && extras {
		return nil, usagef("--social-only does not add two-factor or passkeys")
	}

	providers, err := parseProviders(list)
	if err != nil {
		return nil, err
	}

	if only && len(providers) == 0 {
		return nil, usagef("--social-only needs a provider, for example google")
	}

	return providers, nil
}

// installAuthPages writes the sign-in pages: the social-only set, or the
// full set unless this is an add-on to a project that already has them.
func installAuthPages(
	env *Env, data map[string]string, only, addOn bool, providers []string, force bool,
) ([]registration, error) {
	regs := []registration{{"routes/registry.go", "All", "Auth"}}

	switch {
	case only:
		if err := installSocialOnlyPages(env, data, providers, force); err != nil {
			return nil, err
		}
	case !addOn || force || !exists(env, filepath.Join("routes", "auth.go")):
		for _, name := range authScaffolds(env) {
			if err := installScaffold(env, name, data, force); err != nil {
				return nil, err
			}
		}

		regs = append(regs, pageRegistrations(env, "Login", "Register", "ForgotPassword", "CheckEmail",
			"VerifyEmail", "Dashboard", "ResetPassword")...)
	default:
		return nil, nil
	}

	return regs, nil
}

func installSocial(env *Env, data map[string]string, providers []string, force bool) ([]registration, error) {
	quoted := make([]string, len(providers))
	for i, p := range providers {
		quoted[i] = strconv.Quote(p)
	}

	data["Providers"] = strings.Join(quoted, ", ")
	data["FirstProvider"] = providers[0]

	if err := installScaffold(env, "auth-social", data, force); err != nil {
		return nil, err
	}

	if err := appendEnvExample(env, socialEnv(providers)); err != nil {
		return nil, err
	}

	return []registration{
		{"database/migrations/registry.go", "All", "m" + data["TS3"] + "CreateSocialAccountsTable()"},
		{"routes/registry.go", "All", "Social"},
	}, nil
}

func installPasskeys(env *Env, data map[string]string, force bool) ([]registration, error) {
	if err := installScaffold(env, "auth-passkeys", data, force); err != nil {
		return nil, err
	}

	return []registration{
		{"database/migrations/registry.go", "All", "m" + data["TS6"] + "CreatePasskeyCredentialsTable()"},
		{"routes/registry.go", "All", "Passkeys"},
	}, nil
}

func installAPI(set *flag.FlagSet) func(context.Context, *Env, []string) error {
	force := set.Bool("force", false, "overwrite existing files")

	return func(ctx context.Context, env *Env, _ []string) error {
		data, err := scaffoldData(env)
		if err != nil {
			return err
		}

		if err := resolveLocales(env, nil, data); err != nil {
			return err
		}

		regs, err := installCore(env, data, *force)
		if err != nil {
			return err
		}

		if err := installScaffold(env, "api", data, *force); err != nil {
			return err
		}

		regs = append(regs, registration{"routes/registry.go", "All", "API"})

		// With two-factor authentication installed, tokens need the code too.
		if err := applyAPITwoFactor(env, data); err != nil {
			return err
		}

		if err := appendEnvExample(env, []string{"CORS_ALLOWED_ORIGINS"}); err != nil {
			return err
		}

		if err := finishInstall(ctx, env, regs); err != nil {
			return err
		}

		fmt.Fprint(env.Stdout, apiInstalled())

		return nil
	}
}

// authInstalled is the install:auth handover. It names --locales because
// the generated catalogs are English-only by default (A79): a second
// language nobody asked for is a file the app has to maintain or delete,
// and the generated message test asserts whatever locales exist, so a
// deleted catalog would break it. The flag is the only way to discover
// that the i18n example exists at all.
func authInstalled() string {
	return "\nAuthentication installed. Next:\n\n" +
		"  vukem migrate\n" +
		"  set MAIL_MAILER (smtp, resend or mailtrap) and APP_URL so verification and reset emails work\n" +
		"  go test ./tests/...\n\n" +
		"Messages are generated for " + defaultLocale + " only. For a translated app, ask for the\n" +
		"catalogs up front -- install:auth --locales " + strings.Join(availableLocales(), ",") + " -- and a later\n" +
		"install:auth writes catalogs only for the locales the project already has, so\n" +
		"one you delete is never put back.\n" +
		"  https://alexgalhardo.github.io/vukem/docs/digging-deeper/localization\n\n"
}

// apiInstalled is the install:api handover. It spells out the ability
// model because the generated endpoint is least-privilege: a token carries
// only what the request asked for, so the obvious first call — no
// "abilities" field — issues a key that GET /api/v1/me refuses. Without
// this, that 403 reads as a framework bug instead of the default working
// (A85). Every ability named here is one the scaffold defines; the
// wildcard is not one of them, and the generated schema refuses it.
func apiInstalled() string {
	return "\nAPI installed: POST /api/v1/tokens, GET /api/v1/me, DELETE /api/v1/tokens/current.\n" +
		"Run vukem migrate, and set CORS_ALLOWED_ORIGINS for browser clients.\n\n" +
		"Keys are least-privilege: POST /api/v1/tokens grants only the abilities the\n" +
		"request asks for, out of apiv1.Abilities() in app/controllers/apiv1/abilities.go.\n" +
		`  {"email": "...", "password": "...", "device_name": "cli", "abilities": ["read"]}` + "\n" +
		"  read   GET /api/v1/me and your own read routes\n" +
		"  write  routes that create, change or delete\n" +
		"Omitting the field grants nothing, and an ability the app does not define is a\n" +
		"422, so a typo cannot widen a key. To add one: declare it in abilities.go, then\n" +
		"gate its routes with auth.Ability(acc.API, apiv1.AbilityX) in routes/api.go --\n" +
		"every key issued before it is refused.\n" +
		"  https://alexgalhardo.github.io/vukem/docs/security/api-tokens\n\n"
}

func parseProviders(list string) ([]string, error) {
	var providers []string

	for p := range strings.SplitSeq(list, ",") {
		if p = strings.TrimSpace(strings.ToLower(p)); p == "" {
			continue
		}

		// The scaffold signs users up and links accounts by a verified
		// email; a provider without one would add a button that never
		// signs anyone in.
		if p == "x" {
			return nil, usagef("social provider \"x\" sends no email address, which install:auth needs to create " +
				"and link accounts; wire social.X yourself, for example to link X to a signed-in account " +
				"(docs/authentication.md#social-login-social)")
		}

		if !slices.Contains(socialProviders, p) {
			return nil, usagef("unknown social provider %q (one of %s)", p, strings.Join(socialProviders, ", "))
		}

		providers = append(providers, p)
	}

	return providers, nil
}

// defaultLocale is the locale the generated auth bundle falls back to. It
// is always written: without it every message would answer with its key.
const defaultLocale = "en"

// localeKey holds the resolved locale set in the scaffold data, as a
// comma-separated list. installScaffold refuses to write a catalog without
// it, so a new generator cannot ship locales nobody asked for.
const localeKey = "LocaleList"

// localePath matches a message catalog inside a scaffold,
// app/accounts/lang/<locale>/auth.json.
var localePath = regexp.MustCompile(`(?:^|/)lang/([^/]+)/[^/]+$`)

// availableLocales lists the locales the scaffolds ship catalogs for.
func availableLocales() []string {
	var out []string

	_ = fs.WalkDir(scaffoldFS, "scaffolds", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		if m := localePath.FindStringSubmatch(p); len(m) == 2 && !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}

		return nil
	})

	slices.Sort(out)

	return out
}

// parseLocales validates the --locales list. An unknown locale is a usage
// error rather than a silently missing catalog, and the default locale is
// always part of the result.
func parseLocales(list string) ([]string, error) {
	available := availableLocales()

	var out []string

	for l := range strings.SplitSeq(list, ",") {
		if l = strings.TrimSpace(l); l == "" {
			continue
		}

		if !slices.Contains(available, l) {
			return nil, usagef(
				"no auth message catalog for locale %q (one of %s); translate the generated catalog instead",
				l,
				strings.Join(available, ", "),
			)
		}

		if !slices.Contains(out, l) {
			out = append(out, l)
		}
	}

	if len(out) > 0 && !slices.Contains(out, defaultLocale) {
		out = append([]string{defaultLocale}, out...)
	}

	return out, nil
}

// projectLocales lists the locales the project already has catalogs for.
func projectLocales(env *Env) ([]string, error) {
	entries, err := os.ReadDir(env.path(filepath.Join("app", "accounts", "lang")))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	var out []string

	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}

	return out, nil
}

// resolveLocales records in data which message catalogs the generators may
// write: the requested set, else the ones the project already has, else
// the default locale alone. Taking the project's own set is what makes a
// second run idempotent — a locale the developer deleted is never written
// again by a later install:auth --social or --2fa.
func resolveLocales(env *Env, requested []string, data map[string]string) error {
	locales := requested

	if len(locales) == 0 {
		have, err := projectLocales(env)
		if err != nil {
			return err
		}

		locales = have
	}

	if len(locales) == 0 {
		locales = []string{defaultLocale}
	}

	slices.Sort(locales)

	quoted := make([]string, len(locales))
	for i, l := range locales {
		quoted[i] = strconv.Quote(l)
	}

	data[localeKey] = strings.Join(locales, ",")
	// Locales is the list the generated message test asserts against.
	data["Locales"] = strings.Join(quoted, ", ")

	return nil
}

func scaffoldData(env *Env) (map[string]string, error) {
	mod, err := modulePath(env)
	if err != nil {
		return nil, err
	}

	now := env.Now().UTC()

	return map[string]string{
		"Module": mod,
		"Name":   filepath.Base(env.dirOrDot()),
		"TS1":    now.Format("20060102150405"),
		"TS2":    now.Add(time.Second).Format("20060102150405"),
		"TS3":    now.Add(2 * time.Second).Format("20060102150405"),
		"TS4":    now.Add(3 * time.Second).Format("20060102150405"),
		"TS5":    now.Add(4 * time.Second).Format("20060102150405"),
		"TS6":    now.Add(5 * time.Second).Format("20060102150405"),
	}, nil
}

// installCore installs the shared authentication core (users, accounts,
// tokens, mails) unless the project already has it.
func installCore(env *Env, data map[string]string, force bool) ([]registration, error) {
	if exists(env, filepath.Join("app", "accounts", "accounts.go")) && !force {
		return nil, nil
	}

	if err := installScaffold(env, "auth-core", data, force); err != nil {
		return nil, err
	}

	return []registration{
		{"database/migrations/registry.go", "All", "m" + data["TS1"] + "CreateUsersTable()"},
		{"database/migrations/registry.go", "All", "m" + data["TS2"] + "CreateAuthTables()"},
	}, nil
}

// finishInstall registers the new code and fetches its dependencies.
func finishInstall(ctx context.Context, env *Env, regs []registration) error {
	for _, reg := range regs {
		if err := register(env, reg.file, reg.fn, reg.expr); err != nil {
			return err
		}
	}

	// Scaffolds import packages (auth/hash → x/crypto) the starter did not.
	if err := tool(ctx, env, "go", "mod", "tidy"); err != nil {
		return err
	}

	refreshPageProps(ctx, env)

	return nil
}

// socialOnlyPassed reports whether the user set --social-only. An empty
// value is still set: flag.String cannot tell that apart from the default.
func socialOnlyPassed(set *flag.FlagSet) bool {
	passed := false

	set.Visit(func(f *flag.Flag) {
		if f.Name == "social-only" {
			passed = true
		}
	})

	return passed
}

// installSocialOnlyPages writes a login route whose only controls are the
// provider links. It does not write the email form, registration or reset.
func installSocialOnlyPages(env *Env, data map[string]string, providers []string, force bool) error {
	data["ProviderLinks"] = providerLinks(providers)

	return installScaffold(env, "auth-social-only", data, force)
}

func providerLinks(providers []string) string {
	var b strings.Builder

	for _, p := range providers {
		fmt.Fprintf(&b, "<p><a href=\"/auth/%s/redirect\">Continue with %s</a></p>\n", p, p)
	}

	return b.String()
}

func socialEnv(providers []string) []string {
	var keys []string

	for _, p := range providers {
		up := strings.ToUpper(p)
		if p == "apple" {
			// Apple signs a client secret with a .p8 key instead of sharing one.
			keys = append(keys, "SOCIAL_APPLE_CLIENT_ID", "SOCIAL_APPLE_TEAM_ID", "SOCIAL_APPLE_KEY_ID",
				"SOCIAL_APPLE_PRIVATE_KEY_PATH")

			continue
		}

		keys = append(keys, "SOCIAL_"+up+"_CLIENT_ID", "SOCIAL_"+up+"_CLIENT_SECRET")
	}

	return keys
}

type registration struct{ file, fn, expr string }

// appendEnvExample adds empty KEY= lines to .env.example for keys it does
// not mention yet.
func appendEnvExample(env *Env, keys []string) error {
	p := env.path(".env.example")

	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	text := string(b)
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}

	for _, key := range keys {
		if !strings.Contains(text, key+"=") {
			text += key + "=\n"
		}
	}

	return writeFile(p, []byte(text))
}

// installScaffold renders scaffolds/<name> into the project. It checks
// every destination first, so nothing is written when a file exists.
func installScaffold(env *Env, name string, data map[string]string, force bool) error {
	files, err := collectScaffold(name, data)
	if err != nil {
		return err
	}

	// A doc.go carries nothing but the package comment, so an existing one
	// already does its job: a make:* command that created the package
	// first wrote it. Replacing it would say the same thing, and refusing
	// over it would block the installer on nothing.
	files = slices.DeleteFunc(files, func(f scaffoldFile) bool {
		return path.Base(f.rel) == "doc.go" && exists(env, filepath.FromSlash(f.rel))
	})

	if !force {
		if err := refuseExisting(env, files); err != nil {
			return err
		}
	}

	for _, f := range files {
		dst := env.path(filepath.FromSlash(f.rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return err
		}

		if err := writeFile(dst, f.content); err != nil {
			return err
		}

		fmt.Fprintln(env.Stdout, "created", f.rel)
	}

	return ensureScaffoldPackageDocs(env, files)
}

type scaffoldFile struct {
	rel     string
	content []byte
}

// collectScaffold renders every file of scaffolds/<name> in memory.
func collectScaffold(name string, data map[string]string) ([]scaffoldFile, error) {
	root := "scaffolds/" + name

	var files []scaffoldFile

	locales, wanted := data[localeKey]

	err := fs.WalkDir(scaffoldFS, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		rel := strings.TrimPrefix(p, root+"/")

		if m := localePath.FindStringSubmatch(rel); len(m) == 2 {
			if !wanted {
				return fmt.Errorf("scaffold %s writes %s without a resolved locale set", name, rel)
			}

			if !slices.Contains(strings.Split(locales, ","), m[1]) {
				return nil
			}
		}

		rel = strings.NewReplacer(
			"TS1", data["TS1"], "TS2", data["TS2"], "TS3", data["TS3"], "TS4", data["TS4"], "TS5", data["TS5"],
			"TS6", data["TS6"],
		).Replace(rel)

		content, err := scaffoldFS.ReadFile(p)
		if err != nil {
			return err
		}

		if stub, ok := strings.CutSuffix(rel, ".tmpl"); ok {
			rel = stub

			if content, err = renderScaffold(rel, content, data); err != nil {
				return err
			}
		}

		files = append(files, scaffoldFile{rel, content})

		return nil
	})

	return files, err
}

func refuseExisting(env *Env, files []scaffoldFile) error {
	var taken []string

	for _, f := range files {
		if exists(env, filepath.FromSlash(f.rel)) {
			taken = append(taken, f.rel)
		}
	}

	if len(taken) > 0 {
		return fmt.Errorf(
			"these files already exist (use --force to overwrite):\n  %s",
			strings.Join(taken, "\n  "),
		)
	}

	return nil
}

// ensureScaffoldPackageDocs runs after the files are written, so a doc.go
// the scaffold ships is already on disk and keeps its own wording. A scaffold
// is the first to create a package in any project that does not ship it — a
// hand-rolled one, or a starter whose demo and its doc.go were deleted — and
// the package comment never rides on a generated file (the same rule as the
// generators).
func ensureScaffoldPackageDocs(env *Env, files []scaffoldFile) error {
	seen := map[string]bool{}

	for _, f := range files {
		dir := path.Dir(f.rel)
		if !strings.HasSuffix(f.rel, ".go") || seen[dir] {
			continue
		}

		seen[dir] = true

		if err := ensurePackageDoc(env, dir); err != nil {
			return err
		}
	}

	return nil
}

func renderScaffold(rel string, src []byte, data map[string]string) ([]byte, error) {
	t, err := template.New(rel).Option("missingkey=error").Parse(string(src))
	if err != nil {
		return nil, fmt.Errorf("scaffold %s: %w", rel, err)
	}

	var b bytes.Buffer
	if err := t.Execute(&b, data); err != nil {
		return nil, fmt.Errorf("scaffold %s: %w", rel, err)
	}

	if !strings.HasSuffix(rel, ".go") {
		return b.Bytes(), nil
	}

	out, err := format.Source(b.Bytes())
	if err != nil {
		return nil, errors.Join(fmt.Errorf("scaffold %s produced invalid Go", rel), err)
	}

	return out, nil
}
