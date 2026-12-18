package tts

import (
	"html"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	// Allowlist lowercase single-line SSML tags only (Go RE2 \s matches \n, so use [ \t];
	// W3C SSML element names are lowercase) with quoted attributes on open tags so prose
	// comparisons and generics like List<S> or Map<String, List<Int>> survive intact.
	ssmlTagNames  = `speak|break|emphasis|prosody|say-as|sub|phoneme|mark|p|s|voice|lang|audio|desc|lexicon|lookup|meta|metadata|token|w|mstts:[a-z][a-z-]*|amazon:[a-z][a-z-]*`
	ssmlTag       = regexp.MustCompile(`<(?:(?:` + ssmlTagNames + `)(?:[ \t]+[a-zA-Z_:][\w:.-]*[ \t]*=[ \t]*(?:"[^"\n>]*"|'[^'\n>]*'))*[ \t]*/?|/(?:` + ssmlTagNames + `)[ \t]*)>`)
	codeFenceLine = regexp.MustCompile(`(?m)^\s*` + "```" + `[^\n]*\n?`)
	inlineCode    = regexp.MustCompile("`([^`\n]+)`")
	mdImage       = regexp.MustCompile(`!\[([^\]]*)\]\([^)]+\)`)
	mdLink        = regexp.MustCompile(`\[([^\]]+)\]\([^)]+\)`)
	bareURL       = regexp.MustCompile(`https?://[^\s)>\]]+`)
	mdHeading     = regexp.MustCompile(`(?m)^[ \t]*#{1,6}[ \t]+(.+?)[ \t]*$`)
	// Limit ordered list markers to 1-2 digits so line-leading years like "2025. Next" stay intact.
	mdBullet     = regexp.MustCompile(`(?m)^[ \t]*(?:[-*+]|\d{1,2}\.)[ \t]+`)
	mdRule       = regexp.MustCompile(`(?m)^[ \t]*(?:[-*_][ \t]*){3,}$`)
	mdBoldItalic = regexp.MustCompile(`(\*\*|__)(.+?)(\*\*|__)`)
	multiSpace   = regexp.MustCompile(`[ \t]+`)
	multiNL      = regexp.MustCompile(`\n{3,}`)

	// structuralHeaderInline matches inline section intros such as
	// "Part 1 NASA In March 2026..." and adds colon + ellipsis pause cues:
	// "Part 1: NASA. ... In March 2026..."
	structuralHeaderInline = regexp.MustCompile(`(?m)(^|\n)[ \t]*((?:Part|Section|Chapter|Phase|Act)\s+(?:\d+|[IVXLCDM]+))[ \t]+([A-Z][A-Za-z0-9'’-]*(?:[ \t]+[A-Z][A-Za-z0-9'’-]*){0,2})[ \t]+((?:In|On|At|The|A|An|During|Following|After|Before|When|While|As|By|For|From|With|Since|Until|Under|Over|Between|Through|Across|Despite|Although)\b)`)
	// structuralHeaderTitle matches standalone "Part 1 NASA" titles lacking a colon.
	structuralHeaderTitle = regexp.MustCompile(`^((?:Part|Section|Chapter|Phase|Act)\s+(?:\d+|[IVXLCDM]+))\s+([A-Z].*)$`)

	// initialismToken matches standalone uppercase tokens (2-6 uppercase letters, optional trailing 's').
	initialismToken = regexp.MustCompile(`\b([A-Z]{2,6})(s?)\b`)

	// changERegex matches Chang'e / Chang’e / Chang-e with optional mission number.
	changERegex = regexp.MustCompile(`(?i)\bchang['’\-]e(?:\s*-\s*|\s+)?(\d+)?\b`)

	// initialDotBeforeCap matches single-letter initials like "C. C. Chow" or "J. W. Smith"
	// so the period does not trigger sherpa-onnx's C++ sentence splitter mid-name.
	initialDotBeforeCap = regexp.MustCompile(`\b([A-Z])\.\s+([A-Z])`)

	// emDashRegex matches em-dashes and en-dashes used as parenthetical clause pauses.
	emDashRegex = regexp.MustCompile(`\s*[—–]\s*`)

	// inlineChapterMarker matches publisher-authored chapter anchors such as
	// "[CHAPTER: Intro]" or "[chapter: Deep Dive]" stripped prior to TTS synthesis.
	inlineChapterMarker = regexp.MustCompile(`(?i)\[\s*CHAPTER\s*:\s*([^\]\n]+?)\s*\]`)
)

// Chunk is a preprocessed text segment ready for TTS synthesis along with
// structural boundary metadata for inter-chunk silence injection and chapter anchors.
type Chunk struct {
	Text           string
	ParagraphBreak bool
	ChapterTitle   string
}

// maxChunkRunes and maxChunkPhonemes keep each TTS synthesis chunk safely within
// Kokoro-82M's 510-phoneme ONNX ceiling even after dense acronym/number expansion.
const (
	maxChunkRunes    = 500
	maxChunkPhonemes = 460
)

// spellOutInitialisms lists uppercase acronyms containing vowels that must still
// be spelled out letter-by-letter rather than pronounced as words by G2P.
var spellOutInitialisms = map[string]bool{
	"ILRS":  true,
	"SLS":   true,
	"ESA":   true,
	"CNSA":  true,
	"CASC":  true,
	"CASIC": true,
	"ISRO":  true,
	"JAXA":  true,
	"CSA":   true,
	"UAESA": true,
	"LEO":   true,
	"MEO":   true,
	"GEO":   true,
	"HEO":   true,
	"SSO":   true,
	"GTO":   true,
	"TLI":   true,
	"LOI":   true,
	"TEI":   true,
	"NRHO":  true,
	"DRO":   true,
	"CLPS":  true,
	"HLS":   true,
	"EVA":   true,
	"IVA":   true,
	"ISS":   true,
	"CSS":   true,
	"ESM":   true,
	"ICPS":  true,
	"EUS":   true,
	"OMS":   true,
	"ISRU":  true,
	"ECLSS": true,
	"USSF":  true,
	"USAF":  true,
	"USN":   true,
	"NRO":   true,
	"NGA":   true,
	"NSA":   true,
	"CIA":   true,
	"FBI":   true,
	"FAA":   true,
	"FCC":   true,
	"SEC":   true,
	"EPA":   true,
	"DOE":   true,
	"DOD":   true,
	"API":   true,
	"CLI":   true,
	"GUI":   true,
	"UI":    true,
	"UX":    true,
	"URL":   true,
	"URI":   true,
	"CPU":   true,
	"GPU":   true,
	"TPU":   true,
	"NPU":   true,
	"APU":   true,
	"FPU":   true,
	"ALU":   true,
	"MMU":   true,
	"FPGA":  true,
	"ASIC":  true,
	"IDE":   true,
	"IAM":   true,
	"OIDC":  true,
	"EOF":   true,
	"SLA":   true,
	"SLO":   true,
	"SLI":   true,
	"SRE":   true,
	"AI":    true,
	"NLU":   true,
	"ASR":   true,
	"ION":   false,
	"EKS":   true,
	"AKS":   true,
	"GKE":   true,
	"KV":    true,
	"MOE":   true,
	"LLM":   true,
	"RLHF":  true,
	"RLAIF": true,
	"DPO":   true,
	"GRPO":  true,
	"GGUF":  true,
	"AWQ":   true,
	"GPTQ":  true,
	"ASML":  true,
	"TSMC":  true,
	"SRAM":  true,
	"HBM":   true,
	"RDMA":  true,
}

// pronounceableAcronyms lists all-caps words that should be pronounced as words, never spelled out.
var pronounceableAcronyms = map[string]bool{
	"NASA":   true,
	"NOAA":   true,
	"NATO":   true,
	"DARPA":  true,
	"ARPA":   true,
	"LASER":  true,
	"RADAR":  true,
	"LIDAR":  true,
	"SONAR":  true,
	"RAM":    true,
	"ROM":    true,
	"REST":   true,
	"JSON":   true,
	"YAML":   true,
	"TOML":   true,
	"SIMD":   true,
	"CORS":   true,
	"WASM":   true,
	"GRPC":   false,
	"MIME":   true,
	"PING":   true,
	"CRON":   true,
	"FIFO":   true,
	"LIFO":   true,
	"GUID":   true,
	"UUID":   false,
	"JPEG":   true,
	"GIF":    true,
	"ORION":  true,
	"APOLLO": true,
}

type phoneticRule struct {
	re   *regexp.Regexp
	repl string
}

// phoneticOverrides maps foreign or non-standard proper nouns to phonetic
// respellings tailored for the English Kokoro/espeak-ng G2P pipeline.
var phoneticOverrides = []phoneticRule{
	{regexp.MustCompile(`(?i)\blavochkin\b`), "Lah-votch-keen"},
	{regexp.MustCompile(`(?i)\bbaikonur\b`), "Bye-kuh-noor"},
	{regexp.MustCompile(`(?i)\bjiuquan\b`), "Jee-oh-chwahn"},
	{regexp.MustCompile(`(?i)\bwenchang\b`), "Wen-chahng"},
	{regexp.MustCompile(`(?i)\bxichang\b`), "Shee-chahng"},
	{regexp.MustCompile(`(?i)\btaiyuan\b`), "Tie-yoo-ahn"},
	{regexp.MustCompile(`(?i)\btiangong\b`), "Tyen-gong"},
	{regexp.MustCompile(`(?i)\btianwen\b`), "Tyen-wen"},
	{regexp.MustCompile(`(?i)\btianzhou\b`), "Tyen-joh"},
	{regexp.MustCompile(`(?i)\bshenzhou\b`), "Shen-joh"},
	{regexp.MustCompile(`(?i)\bqueqiao\b`), "Chweh-chyow"},
	{regexp.MustCompile(`(?i)\byutu\b`), "Yoo-too"},
	{regexp.MustCompile(`(?i)\bzhurong\b`), "Joo-rong"},
	{regexp.MustCompile(`(?i)\bmengtian\b`), "Mung-tyen"},
	{regexp.MustCompile(`(?i)\bwentian\b`), "Wen-tyen"},
	{regexp.MustCompile(`(?i)\btianhe\b`), "Tyen-huh"},
	{regexp.MustCompile(`(?i)\bxuntian\b`), "Shwin-tyen"},
	{regexp.MustCompile(`(?i)\blongjiang\b`), "Long-jyahng"},
	{regexp.MustCompile(`(?i)\broscosmos\b`), "Ross-koz-moss"},
	{regexp.MustCompile(`(?i)\bsoyuz\b`), "Soy-ooz"},
	{regexp.MustCompile(`(?i)\bnauka\b`), "Now-kuh"},
	{regexp.MustCompile(`(?i)\bprichal\b`), "Pree-chahl"},
	{regexp.MustCompile(`(?i)\bzvezda\b`), "Zvez-dah"},
	{regexp.MustCompile(`(?i)\bzarya\b`), "Zahr-yah"},
	{regexp.MustCompile(`(?i)\bfregat\b`), "Freh-gaht"},
	{regexp.MustCompile(`(?i)\bvostochny\b`), "Voss-toch-nee"},
	{regexp.MustCompile(`(?i)\bplesetsk\b`), "Pleh-setsk"},
	{regexp.MustCompile(`(?i)\bkourou\b`), "Koo-roo"},
	{regexp.MustCompile(`(?i)\barianespace\b`), "Ah-ree-ahn-spahss"},
	{regexp.MustCompile(`(?i)\bariane\b`), "Ah-ree-ahn"},
	{regexp.MustCompile(`(?i)\btanegashima\b`), "Tah-neh-gah-shee-mah"},
	{regexp.MustCompile(`(?i)\bsriharikota\b`), "Sree-hah-ree-koh-tah"},
	{regexp.MustCompile(`(?i)\bchandrayaan\b`), "Chuhn-druh-yahn"},
	{regexp.MustCompile(`(?i)\bgaganyaan\b`), "Guh-guhn-yahn"},
	{regexp.MustCompile(`(?i)\btsniimash\b`), "Tsnee-mahsh"},
	{regexp.MustCompile(`(?i)\bkhrunichev\b`), "Khroo-nee-chev"},
	{regexp.MustCompile(`(?i)\breshetnev\b`), "Reh-shet-nyev"},
}

// nonSplittingAbbreviations lists lowercase tokens (without trailing period)
// after which a period does NOT end a sentence.
var nonSplittingAbbreviations = map[string]bool{
	"mr": true, "mrs": true, "ms": true, "dr": true, "prof": true,
	"sr": true, "jr": true, "st": true, "mt": true, "ft": true,
	"gen": true, "col": true, "maj": true, "capt": true, "lt": true, "sgt": true,
	"vs": true, "etc": true, "eg": true, "e.g": true, "ie": true, "i.e": true,
	"cf": true, "al": true, "fig": true, "figs": true, "no": true, "nos": true,
	"vol": true, "vols": true, "pt": true, "pts": true, "ch": true, "sec": true,
	"inc": true, "ltd": true, "corp": true, "co": true,
	"jan": true, "feb": true, "mar": true, "apr": true, "jun": true, "jul": true,
	"aug": true, "sep": true, "sept": true, "oct": true, "nov": true, "dec": true,
	"approx": true, "est": true, "dept": true, "gov": true, "u.s": true, "u.k": true, "e.u": true,
}

type chapterSegment struct {
	title string
	body  string
}

func splitChapterSegments(text string) []chapterSegment {
	matches := inlineChapterMarker.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return []chapterSegment{{body: text}}
	}
	var segs []chapterSegment
	pos := 0
	var curTitle string
	for _, m := range matches {
		before := text[pos:m[0]]
		if strings.TrimSpace(before) != "" {
			segs = append(segs, chapterSegment{title: curTitle, body: before})
			curTitle = ""
		}
		curTitle = strings.TrimSpace(text[m[2]:m[3]])
		pos = m[1]
	}
	if rest := text[pos:]; strings.TrimSpace(rest) != "" {
		segs = append(segs, chapterSegment{title: curTitle, body: rest})
	}
	return segs
}

// PreprocessWithOptions runs full normalization with an optional custom phonetics
// overlay, preserving inline [CHAPTER: <Title>] markers as chunk boundaries.
func PreprocessWithOptions(text string, opts PreprocessOptions) []Chunk {
	overlayRules, _ := compilePhoneticEntries(opts.Overlay)
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")

	// Extract chapter markers before stripping SSML so an angle-bracket span cannot swallow a marker.
	segments := splitChapterSegments(text)
	var all []Chunk
	for _, seg := range segments {
		body := normalizeSegmentText(seg.body, overlayRules)
		if body == "" {
			continue
		}
		segChunks := chunkParagraphsWithBreaks(body, maxChunkRunes)
		if len(segChunks) == 0 {
			continue
		}
		if title := cleanChapterTitle(seg.title); title != "" {
			segChunks[0].ChapterTitle = title
			if len(all) > 0 {
				all[len(all)-1].ParagraphBreak = true
			}
		}
		all = append(all, segChunks...)
	}
	if len(all) == 0 {
		return nil
	}
	return all
}

func cleanChapterTitle(title string) string {
	if title == "" {
		return ""
	}
	title = ssmlTag.ReplaceAllString(title, " ")
	title = html.UnescapeString(title)
	return strings.TrimSpace(multiSpace.ReplaceAllString(title, " "))
}

func normalizeSegmentText(text string, overlayRules []overlayPhoneticRule) string {
	// Strip SSML before unescaping HTML so literal &lt;speak&gt; entities stay spoken.
	text = ssmlTag.ReplaceAllString(text, " ")
	text = html.UnescapeString(text)
	text = cleanMarkdown(text)
	text = normalizeStructuralHeaders(text)
	text = normalizeMidSentenceAbbreviations(text)
	text = normalizeAmpersands(text)
	text = applyPhoneticOverrides(text, overlayRules)
	text = normalizeInitialisms(text)
	text = multiSpace.ReplaceAllString(text, " ")
	text = multiNL.ReplaceAllString(text, "\n\n")
	return strings.TrimSpace(text)
}

func cleanMarkdown(text string) string {
	text = codeFenceLine.ReplaceAllString(text, "\n")
	text = mdImage.ReplaceAllString(text, "$1")
	text = mdLink.ReplaceAllString(text, "$1")
	text = bareURL.ReplaceAllString(text, "")
	text = inlineCode.ReplaceAllString(text, "$1")
	text = mdRule.ReplaceAllString(text, "\n\n")
	text = mdHeading.ReplaceAllStringFunc(text, func(line string) string {
		sub := mdHeading.FindStringSubmatch(line)
		if len(sub) < 2 {
			return line
		}
		h := strings.TrimSpace(sub[1])
		if h == "" {
			return ""
		}
		if m := structuralHeaderTitle.FindStringSubmatch(h); len(m) == 3 {
			h = m[1] + ": " + m[2]
		}
		last, _ := utf8.DecodeLastRuneInString(h)
		if !isSentenceEnd(last) && last != ':' && last != ';' {
			h += "."
		}
		return h + "\n\n"
	})
	text = mdBullet.ReplaceAllString(text, "")
	for i := 0; i < 2; i++ {
		text = mdBoldItalic.ReplaceAllString(text, "$2")
	}
	return text
}

func normalizeStructuralHeaders(text string) string {
	return structuralHeaderInline.ReplaceAllStringFunc(text, func(match string) string {
		sub := structuralHeaderInline.FindStringSubmatch(match)
		if len(sub) < 5 {
			return match
		}
		prefix := sub[1]
		partLabel := strings.TrimSpace(sub[2])
		topic := strings.TrimSpace(sub[3])
		nextWord := sub[4]
		return prefix + partLabel + ": " + topic + ". ... " + nextWord
	})
}

var midSentenceAbbreviationRules = []phoneticRule{
	{regexp.MustCompile(`\bU\.S\.A\.`), "U S A"},
	{regexp.MustCompile(`\bU\.S\.`), "U S"},
	{regexp.MustCompile(`\bU\.K\.`), "U K"},
	{regexp.MustCompile(`\bE\.U\.`), "E U"},
	{regexp.MustCompile(`(?i)\be\.g\.,?`), "for example,"},
	{regexp.MustCompile(`(?i)\bi\.e\.,?`), "that is,"},
	{regexp.MustCompile(`(?i)\bvs\.(?:\s|$)`), "versus "},
	{regexp.MustCompile(`\bDr\.\s+`), "Doctor "},
	{regexp.MustCompile(`\bProf\.\s+`), "Professor "},
	{regexp.MustCompile(`\bMr\.\s+`), "Mister "},
	{regexp.MustCompile(`\bMrs\.\s+`), "Misses "},
	{regexp.MustCompile(`\bMs\.\s+`), "Miz "},
	{regexp.MustCompile(`\bSt\.\s+`), "Saint "},
	{regexp.MustCompile(`(?i)\bFig\.\s*(\d+)`), "Figure $1"},
	{regexp.MustCompile(`(?i)\bVol\.\s*(\d+)`), "Volume $1"},
	{regexp.MustCompile(`(?i)\bNo\.\s*(\d+)`), "Number $1"},
	{regexp.MustCompile(`(?i)\bapprox\.\s+`), "approximately "},
}

// normalizeMidSentenceAbbreviations expands dotted abbreviations, initials, and em-dashes
// into spoken words and commas so sherpa-onnx's C++ sentence splitter never breaks a
// sentence in the middle of a name, title, or parenthetical clause.
func normalizeMidSentenceAbbreviations(text string) string {
	for _, rule := range midSentenceAbbreviationRules {
		text = rule.re.ReplaceAllString(text, rule.repl)
	}
	// Apply twice to catch consecutive initials like "C. C. Chow" or "J. R. R. Tolkien".
	for i := 0; i < 3; i++ {
		text = initialDotBeforeCap.ReplaceAllString(text, "$1 $2")
	}
	text = emDashRegex.ReplaceAllString(text, ", ")
	return text
}

func applyPhoneticOverrides(text string, overlayRules []overlayPhoneticRule) string {
	for _, rule := range overlayRules {
		text = rule.re.ReplaceAllString(text, rule.repl)
		if rule.repeat {
			text = rule.re.ReplaceAllString(text, rule.repl)
		}
	}
	text = changERegex.ReplaceAllStringFunc(text, func(m string) string {
		sub := changERegex.FindStringSubmatch(m)
		if len(sub) >= 2 && sub[1] != "" {
			return "Chahng-uh " + sub[1]
		}
		return "Chahng-uh"
	})
	for _, rule := range mlTechPhoneticOverrides {
		text = rule.re.ReplaceAllString(text, rule.repl)
	}
	text = camelCaseAISuffixRule.ReplaceAllString(text, "$1 A I")
	for _, rule := range phoneticOverrides {
		text = rule.re.ReplaceAllString(text, rule.repl)
	}
	return text
}

func normalizeInitialisms(text string) string {
	return initialismToken.ReplaceAllStringFunc(text, func(tok string) string {
		sub := initialismToken.FindStringSubmatch(tok)
		if len(sub) < 3 {
			return tok
		}
		base := sub[1]
		plural := sub[2]
		if pronounceableAcronyms[base] {
			return tok
		}
		if spellOutInitialisms[base] || isConsonantInitialism(base) {
			letters := strings.Join(strings.Split(base, ""), " ")
			if plural != "" {
				// Vowel-ending initialisms (APIs, GPUs, SLAs, MoEs) need "'s" so espeak-ng
				// speaks the letter name + /z/ instead of English words ("is", "us", "as").
				switch base[len(base)-1] {
				case 'A', 'E', 'I', 'O', 'U':
					return letters + "'s"
				default:
					return letters + "s"
				}
			}
			return letters
		}
		return tok
	})
}

func isConsonantInitialism(s string) bool {
	if len(s) < 2 || len(s) > 5 {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case 'A', 'E', 'I', 'O', 'U', 'Y':
			return false
		}
	}
	return true
}

func chunkParagraphsWithBreaks(text string, maxRunes int) []Chunk {
	paragraphs := strings.Split(text, "\n\n")
	var raw []Chunk
	for _, p := range paragraphs {
		p = strings.TrimSpace(strings.ReplaceAll(p, "\n", " "))
		p = multiSpace.ReplaceAllString(p, " ")
		if p == "" {
			continue
		}
		parts := chunk(p, maxRunes)
		for i, part := range parts {
			raw = append(raw, Chunk{
				Text:           part,
				ParagraphBreak: i == len(parts)-1,
			})
		}
	}
	return coalesceChunksWithBreaks(raw, maxRunes)
}

func phonemeBudget(maxRunes int) int {
	if maxRunes > 0 && maxRunes < maxChunkPhonemes {
		return maxRunes
	}
	return maxChunkPhonemes
}

// estimatePhonemes conservatively upper-bounds Kokoro-82M / espeak-ng phoneme tokens
// so dense acronym- and digit-heavy chunks split safely below the 510-phoneme ceiling.
func estimatePhonemes(s string) int {
	total := 0
	runes := []rune(s)
	n := len(runes)
	for i := 0; i < n; {
		r := runes[i]
		if unicode.IsDigit(r) {
			// Multi-digit English numbers ("777", "1,234,567") average ~7-9 espeak-ng phonemes/digit.
			total += 8
			i++
			continue
		}
		if unicode.IsLetter(r) {
			start := i
			for i < n && unicode.IsLetter(runes[i]) {
				i++
			}
			wordLen := i - start
			if wordLen == 1 && unicode.IsUpper(runes[start]) {
				switch runes[start] {
				case 'W':
					total += 6
				case 'H', 'Q', 'X', 'Y', 'Z':
					total += 3
				default:
					total += 2
				}
			} else {
				total += wordLen
			}
			continue
		}
		switch r {
		case '%', '$', '€', '£', '¥', '°', '=', '+', '@', '#', '/', '×', '÷', '~':
			// Spoken symbols expand to full words ("percent", "dollars", "degrees", "equals").
			total += 6
		default:
			total++
		}
		i++
	}
	return total
}

func fitsChunkBudget(s string, maxRunes int) bool {
	return utf8.RuneCountInString(s) <= maxRunes && estimatePhonemes(s) <= phonemeBudget(maxRunes)
}

func coalesceChunksWithBreaks(chunks []Chunk, maxRunes int) []Chunk {
	if len(chunks) <= 1 {
		return chunks
	}
	var out []Chunk
	var cur Chunk
	for _, c := range chunks {
		c.Text = strings.TrimSpace(c.Text)
		if c.Text == "" {
			continue
		}
		if cur.Text == "" {
			cur = c
			continue
		}
		if c.ChapterTitle != "" {
			cur.ParagraphBreak = true
			out = append(out, cur)
			cur = c
			continue
		}
		withPeriod := ensureSentenceEnd(cur.Text)
		candidate := withPeriod + " " + c.Text
		if fitsChunkBudget(candidate, maxRunes) {
			cur.Text = candidate
			cur.ParagraphBreak = c.ParagraphBreak
		} else {
			out = append(out, cur)
			cur = c
		}
	}
	if cur.Text != "" {
		out = append(out, cur)
	}
	return out
}

func ensureSentenceEnd(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	last, _ := utf8.DecodeLastRuneInString(s)
	if !isSentenceEnd(last) && last != ':' && last != ';' {
		return s + "."
	}
	return s
}

func chunk(text string, maxRunes int) []string {
	if fitsChunkBudget(text, maxRunes) {
		return []string{text}
	}
	var out []string
	var buf strings.Builder
	flush := func() {
		s := strings.TrimSpace(buf.String())
		if s != "" {
			out = append(out, s)
		}
		buf.Reset()
	}
	appendPiece := func(piece string) {
		if buf.Len() > 0 {
			candidate := buf.String() + " " + piece
			if !fitsChunkBudget(candidate, maxRunes) {
				flush()
			}
		}
		if buf.Len() > 0 {
			buf.WriteByte(' ')
		}
		buf.WriteString(piece)
	}
	for _, sentence := range splitSentences(text) {
		if !fitsChunkBudget(sentence, maxRunes) {
			for _, part := range splitClausesOrHard(sentence, maxRunes) {
				appendPiece(part)
			}
			continue
		}
		appendPiece(sentence)
	}
	flush()
	return out
}

func splitSentences(text string) []string {
	var out []string
	var buf strings.Builder
	runes := []rune(text)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		buf.WriteRune(r)
		if !isSentenceEnd(r) {
			continue
		}
		// Keep consecutive sentence punctuation (e.g. "..." or "?!") attached.
		if i+1 < len(runes) && isSentenceEnd(runes[i+1]) {
			continue
		}
		if i+1 >= len(runes) || !(unicode.IsSpace(runes[i+1]) || runes[i+1] == '\n') {
			continue
		}
		current := strings.TrimSpace(buf.String())
		if r == '.' && shouldNotSplitAtPeriod(current) {
			continue
		}
		out = append(out, current)
		buf.Reset()
	}
	if s := strings.TrimSpace(buf.String()); s != "" {
		out = append(out, s)
	}
	if len(out) == 0 {
		return []string{text}
	}
	return out
}

func shouldNotSplitAtPeriod(segmentWithTrailingDot string) bool {
	if strings.HasSuffix(segmentWithTrailingDot, "...") {
		return true
	}
	withoutDot := strings.TrimSuffix(segmentWithTrailingDot, ".")
	fields := strings.Fields(withoutDot)
	if len(fields) == 0 {
		return false
	}
	lastWord := strings.TrimLeft(fields[len(fields)-1], `"'([{`)
	lower := strings.ToLower(lastWord)
	if nonSplittingAbbreviations[lower] {
		return true
	}
	// Single-letter initial (e.g. "J." or "U.S.")
	if utf8.RuneCountInString(lastWord) == 1 && unicode.IsUpper([]rune(lastWord)[0]) {
		return true
	}
	return false
}

func isSentenceEnd(r rune) bool {
	switch r {
	case '.', '!', '?', '。', '！', '？':
		return true
	}
	return false
}

// splitClausesOrHard splits an oversized sentence at natural clause delimiters
// ("; ", " — ", ": ", ", ") or word boundaries before falling back to splitHard.
func splitClausesOrHard(s string, maxRunes int) []string {
	if fitsChunkBudget(s, maxRunes) {
		return []string{s}
	}
	for _, sep := range []string{"; ", " — ", ": ", ", ", " "} {
		if !strings.Contains(s, sep) {
			continue
		}
		tokens := strings.Split(s, sep)
		var out []string
		var cur string
		for i, tok := range tokens {
			piece := tok
			if i < len(tokens)-1 && sep != " " {
				piece += strings.TrimRight(sep, " ")
			}
			piece = strings.TrimSpace(piece)
			if piece == "" {
				continue
			}
			if !fitsChunkBudget(piece, maxRunes) {
				if cur != "" {
					out = append(out, cur)
					cur = ""
				}
				if sep == " " {
					out = append(out, splitHard(piece, maxRunes)...)
				} else {
					out = append(out, splitClausesOrHard(piece, maxRunes)...)
				}
				continue
			}
			if cur == "" {
				cur = piece
			} else if fitsChunkBudget(cur+" "+piece, maxRunes) {
				cur += " " + piece
			} else {
				out = append(out, cur)
				cur = piece
			}
		}
		if cur != "" {
			out = append(out, cur)
		}
		if len(out) > 1 {
			return out
		}
	}
	return splitHard(s, maxRunes)
}

func splitHard(s string, maxRunes int) []string {
	rs := []rune(s)
	var out []string
	for len(rs) > 0 {
		limit := maxRunes
		if limit > len(rs) {
			limit = len(rs)
		}
		for limit > 1 && !fitsChunkBudget(string(rs[:limit]), maxRunes) {
			limit--
		}
		out = append(out, string(rs[:limit]))
		rs = rs[limit:]
	}
	return out
}
