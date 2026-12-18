package tts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// PhoneticEntry configures a single custom pronunciation override loaded from
// an external JSON overlay file (`TTS_PHONETICS_FILE`) or passed via PreprocessOptions.
type PhoneticEntry struct {
	Term          string `json:"term,omitempty"`
	Pattern       string `json:"pattern,omitempty"`
	Replacement   string `json:"replacement"`
	Regex         bool   `json:"regex,omitempty"`
	CaseSensitive bool   `json:"case_sensitive,omitempty"`
}

// PreprocessOptions customizes text preprocessing without mutating global state.
type PreprocessOptions struct {
	Overlay []PhoneticEntry
}

// LoadPhoneticsFile parses an optional external JSON phonetics lexicon overlay.
// It accepts either a flat JSON object (`{"Term": "Spoken Form"}`), an object
// with an `"overrides"` / `"rules"` array, or a top-level array of PhoneticEntry.
func LoadPhoneticsFile(path string) ([]PhoneticEntry, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read phonetics file %q: %w", path, err)
	}
	return ParsePhoneticsJSON(raw)
}

func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing struct{}
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return fmt.Errorf("unexpected trailing JSON data")
		}
		return err
	}
	return nil
}

func isWrapperObject(rawMap map[string]json.RawMessage) bool {
	for _, key := range []string{"overrides", "rules"} {
		val, ok := rawMap[key]
		if !ok {
			continue
		}
		v := bytes.TrimSpace(val)
		if len(v) > 0 && (v[0] == '[' || bytes.Equal(v, []byte("null"))) {
			return true
		}
	}
	return false
}

// ParsePhoneticsJSON parses an external phonetics overlay payload.
func ParsePhoneticsJSON(raw []byte) ([]PhoneticEntry, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("phonetics overlay is empty")
	}

	var entries []PhoneticEntry
	switch trimmed[0] {
	case '[':
		if err := decodeStrictJSON(trimmed, &entries); err != nil {
			return nil, fmt.Errorf("parse phonetics array: %w", err)
		}
	case '{':
		var rawMap map[string]json.RawMessage
		if err := decodeStrictJSON(trimmed, &rawMap); err != nil {
			return nil, fmt.Errorf("parse phonetics object: %w", err)
		}
		if isWrapperObject(rawMap) {
			var wrapper struct {
				Overrides []PhoneticEntry `json:"overrides"`
				Rules     []PhoneticEntry `json:"rules"`
			}
			if err := decodeStrictJSON(trimmed, &wrapper); err != nil {
				return nil, fmt.Errorf("parse phonetics wrapper: %w", err)
			}
			entries = append(entries, wrapper.Overrides...)
			entries = append(entries, wrapper.Rules...)
		} else {
			var flat map[string]string
			if err := decodeStrictJSON(trimmed, &flat); err != nil {
				return nil, fmt.Errorf("parse phonetics map: %w", err)
			}
			keys := make([]string, 0, len(flat))
			for k := range flat {
				keys = append(keys, k)
			}
			// Sort longest terms first so compound tokens match before prefixes.
			sort.Slice(keys, func(i, j int) bool {
				if len(keys[i]) != len(keys[j]) {
					return len(keys[i]) > len(keys[j])
				}
				return keys[i] < keys[j]
			})
			for _, k := range keys {
				entries = append(entries, PhoneticEntry{
					Term:        k,
					Replacement: flat[k],
				})
			}
		}
	default:
		return nil, fmt.Errorf("phonetics overlay must be a JSON object or array")
	}

	if _, err := compilePhoneticEntries(entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// isASCIIWordRune matches Go RE2's \b definition ([0-9A-Za-z_]) so non-ASCII letters
// (e.g. Café, Über, Škoda) fall back to explicit delimiter boundaries instead of a dead \b.
func isASCIIWordRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_'
}

type overlayPhoneticRule struct {
	re     *regexp.Regexp
	repl   string
	repeat bool
}

func compilePhoneticEntries(entries []PhoneticEntry) ([]overlayPhoneticRule, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	rules := make([]overlayPhoneticRule, 0, len(entries))
	for i, e := range entries {
		term := strings.TrimSpace(e.Term)
		pat := strings.TrimSpace(e.Pattern)
		if pat == "" {
			pat = term
		}
		if pat == "" {
			return nil, fmt.Errorf("phonetics entry %d: empty term/pattern", i)
		}
		if strings.TrimSpace(e.Replacement) == "" {
			return nil, fmt.Errorf("phonetics entry %d (%q): empty replacement", i, pat)
		}
		var (
			expr      string
			usedDelim bool
			repl      = e.Replacement
		)
		if e.Regex {
			expr = pat
		} else {
			first, _ := utf8.DecodeRuneInString(pat)
			last, _ := utf8.DecodeLastRuneInString(pat)
			escapedRepl := strings.ReplaceAll(repl, "$", "$$")
			groupIdx := 0
			var b strings.Builder
			if !e.CaseSensitive {
				b.WriteString(`(?i)`)
			}
			var prefixRepl, suffixRepl string
			if isASCIIWordRune(first) {
				b.WriteString(`\b`)
			} else {
				usedDelim = true
				groupIdx++
				b.WriteString(`(^|[\s(\["'])`)
				prefixRepl = fmt.Sprintf("${%d}", groupIdx)
			}
			b.WriteString(regexp.QuoteMeta(pat))
			if isASCIIWordRune(last) {
				b.WriteString(`\b`)
			} else {
				usedDelim = true
				groupIdx++
				b.WriteString(`($|[\s.,;:!?\)\]"'])`)
				suffixRepl = fmt.Sprintf("${%d}", groupIdx)
			}
			expr = b.String()
			repl = prefixRepl + escapedRepl + suffixRepl
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return nil, fmt.Errorf("phonetics entry %d (%q): %w", i, pat, err)
		}
		// Run a second pass for non-ASCII delimiter-bounded rules when the replacement
		// itself cannot re-match, so adjacent occurrences ("Łódź Łódź") both expand.
		repeat := usedDelim && !re.MatchString(e.Replacement)
		rules = append(rules, overlayPhoneticRule{re: re, repl: repl, repeat: repeat})
	}
	return rules, nil
}

// ampersandRules normalize ampersands and common ampersand pairs before initialism expansion
// so Kokoro-82M never drops or slurs "&" in titles like "Daily Tech & AI Briefing".
var ampersandRules = []phoneticRule{
	{regexp.MustCompile(`(?i)\bTech\s*&\s*AI\b`), "Tech and A I"},
	{regexp.MustCompile(`(?i)\bR\s*&\s*D\b`), "R and D"},
	{regexp.MustCompile(`(?i)\bQ\s*&\s*A\b`), "Q and A"},
	{regexp.MustCompile(`(?i)\bM\s*&\s*A\b`), "M and A"},
	{regexp.MustCompile(`(\S)[ \t]*&[ \t]*(\S)`), "$1 and $2"},
	{regexp.MustCompile(`&`), " and "},
}

// camelCaseAISuffixRule splits CamelCase *AI brand names (CrewAI, MistralAI, TogetherAI,
// ScaleAI, AssemblyAI) into "<Prefix> A I" after explicit brand rules run.
var camelCaseAISuffixRule = regexp.MustCompile(`\b([A-Z][a-z]{2,})AI\b`)

// mlTechPhoneticOverrides normalizes AI labs, model families, quantization formats,
// inference runtimes, data systems, silicon interconnects, and cloud/systems terms
// into Kokoro-82M / espeak-ng friendly spellings with boundary-safe plural/possessive support.
var mlTechPhoneticOverrides = []phoneticRule{
	// 1. AI Labs & Frontier Model Families
	{regexp.MustCompile(`(?i)\bopenai\b`), "Open A I"},
	{regexp.MustCompile(`\bxAI\b`), "X A I"},
	{regexp.MustCompile(`(?i)\bgenai\b`), "Gen A I"},
	{regexp.MustCompile(`(?i)\bdeepseek\b`), "Deep Seek"},
	{regexp.MustCompile(`(?i)\bdeepmind\b`), "Deep Mind"},
	{regexp.MustCompile(`(?i)\bqwen\b`), "Kwen"},
	{regexp.MustCompile(`(?i)\bnemotron\b`), "Nemo-tron"},
	{regexp.MustCompile(`(?i)\bmixtral\b`), "Mix-trahl"},
	{regexp.MustCompile(`(?i)\bnotebooklm\b`), "Notebook L M"},

	// 2. Architecture, Fine-Tuning & Quantization Terms
	{regexp.MustCompile(`(?i)\bqlora(s?)\b`), "Q Laura$1"},
	{regexp.MustCompile(`(?i)\blora(s?)\b`), "Laura$1"},
	{regexp.MustCompile(`\bDoRA(s?)\b`), "Dora$1"},
	{regexp.MustCompile(`\bRoPE\b`), "rope"},
	{regexp.MustCompile(`\bMoEs\b`), "M O E's"},
	{regexp.MustCompile(`\bMoE\b`), "M O E"},
	{regexp.MustCompile(`(?i)\bswiglu\b`), "Swig-loo"},
	{regexp.MustCompile(`(?i)\bnvfp4\b`), "N V F P four"},
	{regexp.MustCompile(`(?i)\bmxfp8\b`), "M X F P eight"},
	{regexp.MustCompile(`(?i)\bfp16\b`), "F P sixteen"},
	{regexp.MustCompile(`(?i)\bfp8\b`), "F P eight"},
	{regexp.MustCompile(`(?i)\bfp4\b`), "F P four"},
	{regexp.MustCompile(`(?i)\bbf16\b`), "B F sixteen"},
	{regexp.MustCompile(`(?i)\bint8\b`), "int eight"},
	{regexp.MustCompile(`(?i)\bint4\b`), "int four"},

	// 3. Inference Runtimes, Frameworks & Data Systems
	{regexp.MustCompile(`(?i)\bvllm\b`), "V L L M"},
	{regexp.MustCompile(`(?i)\bsglang\b`), "S G Lang"},
	{regexp.MustCompile(`(?i)\btensorrt\b`), "Tensor R T"},
	{regexp.MustCompile(`(?i)\bllamaindex\b`), "Llama Index"},
	{regexp.MustCompile(`(?i)\blangchain\b`), "Lang Chain"},
	{regexp.MustCompile(`(?i)\blanggraph\b`), "Lang Graph"},
	{regexp.MustCompile(`(?i)\bpydantic\b`), "Pie-dantic"},
	{regexp.MustCompile(`(?i)\bpytorch\b`), "Pie-torch"},
	{regexp.MustCompile(`(?i)\bpymc\b`), "Pie M C"},
	{regexp.MustCompile(`(?i)\bnumpy\b`), "Num-pie"},
	{regexp.MustCompile(`(?i)\bscipy\b`), "Sigh-pie"},
	{regexp.MustCompile(`(?i)\bfastapi\b`), "Fast A P I"},
	{regexp.MustCompile(`(?i)\bgraphql\b`), "Graph Q L"},
	{regexp.MustCompile(`(?i)\bpostgresql\b`), "Postgres Q L"},
	{regexp.MustCompile(`(?i)\bsqlite\b`), "S Q Lite"},
	{regexp.MustCompile(`(?i)\bpgvector\b`), "P G vector"},
	{regexp.MustCompile(`(?i)\bduckdb\b`), "Duck D B"},
	{regexp.MustCompile(`(?i)\bclickhouse\b`), "Click House"},

	// 4. Publishing, Cloud, Silicon & Systems Terms
	{regexp.MustCompile(`(?i)\bn\s+v\s+i\s+d\s+i\s+a\b`), "Envidia"},
	{regexp.MustCompile(`(?i)\bnvidia\b`), "Envidia"},
	{regexp.MustCompile(`(?i)\bnvlink(s?)\b`), "N V Link$1"},
	{regexp.MustCompile(`(?i)\bnvswitch(es)?\b`), "N V Switch$1"},
	{regexp.MustCompile(`(?i)\bnvme\b`), "N V M E"},
	{regexp.MustCompile(`(?i)\bnvram\b`), "N V RAM"},
	{regexp.MustCompile(`(?i)\bnvl(\d+)\b`), "N V L $1"},
	{regexp.MustCompile(`(?i)\bcuda\b`), "Cooda"},
	{regexp.MustCompile(`(?i)\bonnx\b`), "Onyx"},
	{regexp.MustCompile(`(?i)\barxiv\b`), "archive"},
	{regexp.MustCompile(`(?i)\ba16z\b`), "A sixteen Z"},
	{regexp.MustCompile(`(?i)\bsubstack\b`), "Sub-stack"},
	{regexp.MustCompile(`(?i)\bgithub\b`), "Git Hub"},
	{regexp.MustCompile(`(?i)\bgitops\b`), "Git Ops"},
	{regexp.MustCompile(`(?i)\bfinops\b`), "Fin Ops"},
	{regexp.MustCompile(`(?i)\bdevops\b`), "Dev Ops"},
	{regexp.MustCompile(`(?i)\bmlops\b`), "M L Ops"},
	{regexp.MustCompile(`(?i)\boauth\b`), "Oh Auth"},
	{regexp.MustCompile(`(?i)\bgrpc\b`), "G R P C"},
	{regexp.MustCompile(`(?i)\bmtls\b`), "M T L S"},
	{regexp.MustCompile(`(?i)\bk8s\b`), "Kubernetes"},
	{regexp.MustCompile(`(?i)\bk3s\b`), "K three S"},
}

func normalizeAmpersands(text string) string {
	for _, rule := range ampersandRules {
		text = rule.re.ReplaceAllString(text, rule.repl)
	}
	return text
}
