package z

import (
	"net/mail"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

type strCheck func(o *opts[string], c *pctx, path, v string)

// StringSchema parses strings. It rejects invalid UTF-8 and control
// characters other than tab, newline and carriage return (A05).
type StringSchema struct {
	o      opts[string]
	pre    []func(string) string
	checks []strCheck
	// omitEmpty skips the checks when the value is empty after the
	// pre-steps, so an optional enum or a bounded optional string can be
	// described in one schema.
	omitEmpty bool
	// allowControl lets control characters reach the rules; invalid UTF-8
	// is still refused.
	allowControl bool
}

// String returns a schema for string values. The empty string is a valid
// string; use Min(1) (or the "required" tag) to reject it.
func String() StringSchema { return StringSchema{} }

func (s StringSchema) with(pre func(string) string, check strCheck) StringSchema {
	s.o = s.o.clone()
	s.pre = slices.Clip(s.pre)
	s.checks = slices.Clip(s.checks)

	if pre != nil {
		s.pre = append(s.pre, pre)
	}

	if check != nil {
		s.checks = append(s.checks, check)
	}

	return s
}

// WithMessage sets the message of the rule declared just before it, for a
// rule that needs its own text (two Regex rules on one field):
//
//	z.String().Min(3).WithMessage("Too short.").Regex(re).WithMessage("Bad format.")
//
// The placeholders of [StringSchema.Message] work. The issue keeps its code
// and params but loses its key, so a custom text is not translated. It wins
// over Message. Pre-steps (Trim, ToLower...) are not rules; it panics when no
// rule precedes it.
func (s StringSchema) WithMessage(message string) StringSchema {
	if len(s.checks) == 0 {
		panic("z: WithMessage needs a rule before it")
	}

	// The rule is wrapped, so a schema that never uses WithMessage pays
	// nothing for it: no field, no check in the loop.
	s.checks = slices.Clone(s.checks)
	last := s.checks[len(s.checks)-1]
	s.checks[len(s.checks)-1] = func(o *opts[string], c *pctx, path, v string) {
		n := len(c.issues)

		last(o, c, path, v)
		useMessage(c, n, path, message)
	}

	return s
}

// GoType implements AnySchema.
func (StringSchema) GoType() reflect.Type { return reflect.TypeFor[string]() }

func (s StringSchema) optional() bool { return s.o.optional || s.o.hasDef }

func (s StringSchema) asOptional() AnySchema { return s.Optional() }

func (s StringSchema) parseAny(c *pctx, path string, in any, present bool) (val any, isSet, ok bool) {
	v, set, ok := parse(&s.o, c, path, in, present, false, s.core)
	return v, set, ok
}

func (s StringSchema) core(c *pctx, path string, in any) (string, bool) {
	v, isStr := in.(string)
	if !isStr {
		s.o.issue(
			c,
			path,
			CodeInvalidType,
			CodeInvalidType,
			map[string]any{"expected": "a string", "received": typeName(in)},
		)
		return "", false
	}

	if !s.text(v) {
		s.o.issue(c, path, CodeInvalidString, "string.utf8", nil)
		return "", false
	}

	for _, p := range s.pre {
		v = p(v)
	}

	// Fail closed: a Preprocess func must not reintroduce what the first
	// check rejected.
	if len(s.pre) > 0 && !s.text(v) {
		s.o.issue(c, path, CodeInvalidString, "string.utf8", nil)
		return "", false
	}

	// After the pre-steps, so a form field holding only spaces is empty
	// once Trim ran, and before the checks, which is the whole point. A
	// default replaces the empty value, which is the line of Go this
	// removes: if o.Format == "" { o.Format = "png" }.
	if s.omitEmpty && v == "" {
		if s.o.hasDef {
			return s.o.def, true
		}

		return v, true
	}

	before := len(c.issues)

	for _, chk := range s.checks {
		chk(&s.o, c, path, v)

		if c.bail && len(c.issues) > before {
			break
		}
	}

	return v, len(c.issues) == before
}

// text reports whether v may reach the rules: valid UTF-8 without control
// characters, or only valid UTF-8 after AllowControl.
func (s StringSchema) text(v string) bool {
	if s.allowControl {
		return utf8.ValidString(v)
	}

	return safeText(v)
}

// AllowControl lets control characters (a bell, an escape, a NUL) through
// to the rules instead of refusing them with "string.utf8", for a field
// whose domain validates them itself and answers its own error, the same
// one its other surfaces (a CLI, a service) give. Invalid UTF-8 is still
// refused. The value then reaches the handler with those characters, so
// the domain must refuse or strip them before storing or echoing it. The
// tag form is `validate:"rawtext"`.
func (s StringSchema) AllowControl() StringSchema {
	s = s.with(nil, nil)
	s.allowControl = true

	return s
}

// safeText reports whether v is valid UTF-8 without control characters
// other than tab, newline and carriage return.
func safeText(v string) bool {
	return utf8.ValidString(v) && !strings.ContainsFunc(v, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t'
	})
}

// Parse implements Schema.
func (s StringSchema) Parse(in any) (string, error) { return parseRoot[string](s, in) }

// Check implements Schema.
func (s StringSchema) Check(v string) error { return checkValue(s, v) }

// Trim removes leading and trailing white space before checks.
func (s StringSchema) Trim() StringSchema { return s.with(strings.TrimSpace, nil) }

// ToLower lower-cases the value before checks.
func (s StringSchema) ToLower() StringSchema { return s.with(strings.ToLower, nil) }

// ToUpper upper-cases the value before checks.
func (s StringSchema) ToUpper() StringSchema { return s.with(strings.ToUpper, nil) }

// Preprocess normalizes the value with fn before checks, e.g. stripping a
// phone number down to digits so Regex sees the normalized form.
// Pre-steps (Trim, ToLower, ToUpper, Preprocess) run in declaration order
// after the UTF-8 check and before every check (Min, Regex, Email...);
// Transform runs after the checks, and Refine last. The result is checked
// again for invalid UTF-8 and control characters (fail closed). The
// normalized value is what JSON Schema keywords (pattern, minLength...)
// describe. Preprocess panics if fn is nil.
func (s StringSchema) Preprocess(fn func(string) string) StringSchema {
	if fn == nil {
		panic("z: StringSchema.Preprocess: nil func")
	}

	return s.with(fn, nil)
}

// Min requires at least n characters (runes).
func (s StringSchema) Min(n int) StringSchema {
	return s.kw("minLength", n).with(nil, func(o *opts[string], c *pctx, path, v string) {
		if utf8.RuneCountInString(v) < n {
			o.issue(c, path, CodeTooSmall, "too_small.string", map[string]any{"min": n})
		}
	})
}

// Max allows at most n characters (runes).
func (s StringSchema) Max(n int) StringSchema {
	return s.kw("maxLength", n).with(nil, func(o *opts[string], c *pctx, path, v string) {
		if utf8.RuneCountInString(v) > n {
			o.issue(c, path, CodeTooBig, "too_big.string", map[string]any{"max": n})
		}
	})
}

// Len requires exactly n characters (runes).
func (s StringSchema) Len(n int) StringSchema {
	return s.kw("minLength", n).kw("maxLength", n).with(nil, func(o *opts[string], c *pctx, path, v string) {
		if l := utf8.RuneCountInString(v); l != n {
			code := CodeTooSmall
			if l > n {
				code = CodeTooBig
			}

			o.issue(c, path, code, "exact.string", map[string]any{"len": n})
		}
	})
}

// required is Min(1) reported as CodeTooSmall with the "required" message,
// the meaning of the "required" tag on a string.
func (s StringSchema) required() StringSchema {
	return s.kw("minLength", 1).with(nil, func(o *opts[string], c *pctx, path, v string) {
		if v == "" {
			o.issue(c, path, CodeTooSmall, CodeRequired, map[string]any{"min": 1})
		}
	})
}

// NonEmpty is Min(1).
func (s StringSchema) NonEmpty() StringSchema { return s.Min(1) }

func (s StringSchema) format(key string, valid func(string) bool, params map[string]any) StringSchema {
	return s.with(nil, func(o *opts[string], c *pctx, path, v string) {
		if !valid(v) {
			o.issue(c, path, CodeInvalidString, key, params)
		}
	})
}

// Email requires an email address (addr-spec, no display name).
func (s StringSchema) Email() StringSchema {
	return s.kw("format", "email").format("string.email", func(v string) bool {
		a, err := mail.ParseAddress(v)
		return err == nil && a.Address == v && a.Name == "" && strings.Contains(v[strings.LastIndexByte(v, '@'):], ".")
	}, nil)
}

// URL requires an absolute http or https URL.
func (s StringSchema) URL() StringSchema {
	return s.kw("format", "uri").format("string.url", func(v string) bool {
		u, err := url.Parse(v)
		return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
	}, nil)
}

var (
	uuidRe       = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	ulidRe       = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Za-hjkmnp-tv-z]{25}$`)
	numericRe    = regexp.MustCompile(`^-?\d+(\.\d+)?$`)
	alphaRe      = regexp.MustCompile(`^\p{L}+$`)
	alphanumRe   = regexp.MustCompile(`^[\p{L}\p{N}]+$`)
	asciiAlnumRe = regexp.MustCompile(`^[A-Za-z0-9]+$`)
	noSpacesRe   = regexp.MustCompile(`^\S+$`)
)

// UUID requires a UUID in canonical form.
func (s StringSchema) UUID() StringSchema {
	return s.kw("format", "uuid").format("string.uuid", uuidRe.MatchString, nil)
}

// ULID requires a ULID.
func (s StringSchema) ULID() StringSchema {
	return s.kw("pattern", ulidRe.String()).format("string.ulid", ulidRe.MatchString, nil)
}

// Alpha requires letters only.
func (s StringSchema) Alpha() StringSchema {
	return s.kw("pattern", alphaRe.String()).format("string.alpha", alphaRe.MatchString, nil)
}

// Alphanum requires letters and digits only.
func (s StringSchema) Alphanum() StringSchema {
	return s.kw("pattern", alphanumRe.String()).format("string.alphanum", alphanumRe.MatchString, nil)
}

// ASCIIAlnum requires ASCII letters (A-Z, a-z) and ASCII digits (0-9) only.
func (s StringSchema) ASCIIAlnum() StringSchema {
	return s.kw("pattern", asciiAlnumRe.String()).format("string.ascii_alnum", asciiAlnumRe.MatchString, nil)
}

// NoSpaces rejects strings containing any Unicode whitespace character.
func (s StringSchema) NoSpaces() StringSchema {
	return s.kw("pattern", noSpacesRe.String()).format("string.no_spaces", func(v string) bool {
		return v != "" && !strings.ContainsFunc(v, unicode.IsSpace)
	}, nil)
}

// Pattern requires a match of re and attaches message as the rule's custom
// error text. It is shorthand for s.Regex(re).WithMessage(message).
func (s StringSchema) Pattern(re *regexp.Regexp, message string) StringSchema {
	return s.Regex(re).WithMessage(message)
}

// PasswordPolicy configures declarative password strength rules for
// [StringSchema.PasswordPolicy]. Zero values omit the corresponding check.
type PasswordPolicy struct {
	Min    int
	Max    int
	Lower  bool
	Upper  bool
	Digit  bool
	Symbol bool
}

// PasswordPolicy chains the length and character-class rules configured in p,
// emitting structured i18n issue keys (too_small.string, too_big.string,
// string.has_lower, string.has_upper, string.has_digit, string.has_symbol).
func (s StringSchema) PasswordPolicy(p PasswordPolicy) StringSchema {
	if p.Min > 0 {
		s = s.Min(p.Min)
	}

	if p.Max > 0 {
		s = s.Max(p.Max)
	}

	if p.Lower {
		s = s.HasLower()
	}

	if p.Upper {
		s = s.HasUpper()
	}

	if p.Digit {
		s = s.HasDigit()
	}

	if p.Symbol {
		s = s.HasSymbol()
	}

	return s
}

// Numeric requires a decimal number written as a string.
func (s StringSchema) Numeric() StringSchema {
	return s.kw("pattern", numericRe.String()).format("string.numeric", numericRe.MatchString, nil)
}

// The Has* rules carry no JSON Schema keyword: "contains a character of a
// class" chained across classes needs lookaheads, and one pattern would
// replace the others.

// HasLower requires at least one lowercase letter (unicode.IsLower).
func (s StringSchema) HasLower() StringSchema {
	return s.hasRune("string.has_lower", unicode.IsLower)
}

// HasUpper requires at least one uppercase letter (unicode.IsUpper).
func (s StringSchema) HasUpper() StringSchema {
	return s.hasRune("string.has_upper", unicode.IsUpper)
}

// HasDigit requires at least one decimal digit (unicode.IsDigit, so digits
// of other scripts count).
func (s StringSchema) HasDigit() StringSchema {
	return s.hasRune("string.has_digit", unicode.IsDigit)
}

// HasSymbol requires at least one punctuation or symbol character
// (unicode.IsPunct or unicode.IsSymbol); spaces do not count.
func (s StringSchema) HasSymbol() StringSchema {
	return s.hasRune("string.has_symbol", func(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) })
}

func (s StringSchema) hasRune(key string, class func(rune) bool) StringSchema {
	return s.format(key, func(v string) bool { return strings.IndexFunc(v, class) >= 0 }, nil)
}

// Regex requires a match of re.
func (s StringSchema) Regex(re *regexp.Regexp) StringSchema {
	return s.kw("pattern", re.String()).format("string.regex", re.MatchString, nil)
}

// StartsWith requires prefix.
func (s StringSchema) StartsWith(prefix string) StringSchema {
	return s.kw("pattern", "^"+regexp.QuoteMeta(prefix)).
		format("string.starts_with", func(v string) bool { return strings.HasPrefix(v, prefix) },
			map[string]any{"prefix": prefix})
}

// EndsWith requires suffix.
func (s StringSchema) EndsWith(suffix string) StringSchema {
	return s.kw("pattern", regexp.QuoteMeta(suffix)+"$").
		format("string.ends_with", func(v string) bool { return strings.HasSuffix(v, suffix) },
			map[string]any{"suffix": suffix})
}

// Includes requires substring.
func (s StringSchema) Includes(substring string) StringSchema {
	return s.kw("pattern", regexp.QuoteMeta(substring)).
		format("string.includes", func(v string) bool { return strings.Contains(v, substring) },
			map[string]any{"substring": substring})
}

// OneOf requires one of values (see also Enum).
func (s StringSchema) OneOf(values ...string) StringSchema {
	return s.kw("enum", values).with(nil, func(o *opts[string], c *pctx, path, v string) {
		if !slices.Contains(values, v) {
			o.issue(c, path, CodeInvalidEnum, CodeInvalidEnum, map[string]any{"options": values})
		}
	})
}

// OmitEmpty accepts the empty string, skipping every check after the
// pre-steps (Trim, ToLower, Preprocess). It is how an optional enum is
// written — OneOf alone rejects "" — and it is what the "omitempty"
// validate tag maps to.
//
// It is not Optional: Optional governs an **absent** key, while this
// governs a **present but empty** value, and a browser form sends the
// second, not the first. A field that may be either takes both.
//
// Transform and Refine still run, so a normalisation step sees the empty
// value; return nil from Refine for it when that is intended.
func (s StringSchema) OmitEmpty() StringSchema {
	s.o = s.o.clone()
	s.omitEmpty = true

	return s
}

// Optional allows the key to be absent (the zero value is used).
func (s StringSchema) Optional() StringSchema { s.o = s.o.withOptional(); return s }

// Nullable allows null.
func (s StringSchema) Nullable() StringSchema { s.o = s.o.withNullable(); return s }

// Default uses v when the key is absent.
func (s StringSchema) Default(v string) StringSchema {
	s.o = s.o.withDefault(v)

	return s
}

// Refine adds a custom check; return FieldError for nested paths or
// FieldErrorKey for a translatable message.
func (s StringSchema) Refine(fn func(string) error) StringSchema {
	s.o = s.o.withRefine(fn)

	return s
}

// Transform maps the value after the checks; Refine sees the result. Use
// Preprocess to normalize before the checks.
func (s StringSchema) Transform(fn func(string) string) StringSchema {
	s.o = s.o.withTransform(fn)

	return s
}

// Message overrides the message for an issue code (or a detailed key such
// as "too_small.string"). Placeholders: {field}, {min}, {max}, ...
func (s StringSchema) Message(code, message string) StringSchema {
	s.o = s.o.withMessage(code, message)

	return s
}

// Describe sets a description used by schema exports.
func (s StringSchema) Describe(text string) StringSchema {
	s.o = s.o.withDescribe(text)
	return s
}

// Keyword adds a JSON Schema keyword to the exported schema, for what the
// rules cannot say ("x-" vendor keywords, "contentMediaType", "examples").
// It does not validate anything and replaces a keyword of the same name,
// including one a rule set ("format"); it must not break the schema: use it
// for annotations.
func (s StringSchema) Keyword(k string, v any) StringSchema { return s.kw(k, v) }

func (s StringSchema) kw(k string, v any) StringSchema {
	s.o = s.o.clone()
	s.o.setKW(k, v)

	return s
}
