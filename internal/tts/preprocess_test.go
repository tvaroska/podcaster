package tts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func preprocessTexts(text string) []string {
	chunks := PreprocessWithOptions(text, PreprocessOptions{})
	if len(chunks) == 0 {
		return nil
	}
	out := make([]string, len(chunks))
	for i, c := range chunks {
		out[i] = c.Text
	}
	return out
}

func TestPreprocessStripsSSML(t *testing.T) {
	chunks := preprocessTexts(`<speak>Hello <break time="300ms"/> world &amp; friends.</speak>`)
	if len(chunks) != 1 {
		t.Fatalf("chunks: %v", chunks)
	}
	if strings.Contains(chunks[0], "<") || strings.Contains(chunks[0], "&") {
		t.Fatalf("ssml or raw ampersand leaked: %q", chunks[0])
	}
	if !strings.Contains(chunks[0], "Hello") || !strings.Contains(chunks[0], "world and friends.") {
		t.Fatalf("lost text: %q", chunks[0])
	}
}

func TestPreprocessPreservesPlainTextComparisons(t *testing.T) {
	input := "System check: latency < 5ms and throughput > 100 req/s."
	chunks := preprocessTexts(input)
	if len(chunks) != 1 {
		t.Fatalf("expected 1 chunk, got %v", chunks)
	}
	if chunks[0] != input {
		t.Fatalf("got %q, want %q", chunks[0], input)
	}
}

func TestPreprocessChunksLongText(t *testing.T) {
	sentence := strings.Repeat("This is a reasonably long sentence about the daily briefing. ", 80)
	chunks := preprocessTexts(sentence)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d (%d runes)", len(chunks), utf8.RuneCountInString(sentence))
	}
	for _, c := range chunks {
		if utf8.RuneCountInString(c) > maxChunkRunes {
			t.Fatalf("chunk too long: %d", utf8.RuneCountInString(c))
		}
	}
}

func TestChunkSeparatorBoundary(t *testing.T) {
	// Two sentences whose lengths sum to exactly maxRunes (so adding a space separator exceeds maxRunes).
	half := maxChunkRunes/2 - 1
	s1 := strings.Repeat("a", half) + "."
	s2 := strings.Repeat("b", half) + "."
	got := chunk(s1+" "+s2, maxChunkRunes)
	if len(got) != 2 {
		t.Fatalf("expected 2 chunks, got %d", len(got))
	}
	for i, c := range got {
		if n := utf8.RuneCountInString(c); n > maxChunkRunes {
			t.Fatalf("chunk %d rune count %d exceeds %d", i, n, maxChunkRunes)
		}
	}
}

func TestPreprocessCleansMarkdownAndSplitsParagraphs(t *testing.T) {
	input := "# Morning Briefing\n\n- **First** update with `inline_code` and a [report link](https://example.com/a).\n- Second bullet point https://example.com/raw\n\n---\n\nSecond paragraph after rule."
	chunks := preprocessTexts(input)
	if len(chunks) != 1 {
		t.Fatalf("expected short paragraphs to coalesce into 1 chunk, got %d: %#v", len(chunks), chunks)
	}
	got := chunks[0]
	if !strings.HasPrefix(got, "Morning Briefing. ") {
		t.Fatalf("expected heading prefix with period, got %q", got)
	}
	if strings.ContainsAny(got, "*`#[]") || strings.Contains(got, "https://") {
		t.Fatalf("markdown or URL leaked into chunk: %q", got)
	}
	if !strings.Contains(got, "First update with inline_code and a report link.") {
		t.Fatalf("unexpected cleaned list in chunk: %q", got)
	}
	if !strings.HasSuffix(got, "Second bullet point. Second paragraph after rule.") {
		t.Fatalf("expected coalesced paragraphs with sentence punctuation, got %q", got)
	}

	// Verify paragraphs whose combined length exceeds maxChunkRunes stay in separate chunks.
	p1 := "First long section. " + strings.Repeat("alpha ", 45) + "end."
	p2 := "Second long section. " + strings.Repeat("bravo ", 45) + "end."
	splitChunks := preprocessTexts(p1 + "\n\n" + p2)
	if len(splitChunks) != 2 {
		t.Fatalf("expected 2 chunks for long paragraphs, got %d", len(splitChunks))
	}
	if splitChunks[0] != p1 || splitChunks[1] != p2 {
		t.Fatalf("unexpected split paragraph chunks: %#v", splitChunks)
	}
}

func TestPreprocessInitialismsPhoneticsAndStructuralHeaders(t *testing.T) {
	input := "Part 1 NASA In March 2026, ESA and CNSA reviewed the ILRS architecture with SLS and Lavochkin for Chang'e-6 at Baikonur."
	chunks := preprocessTexts(input)
	if len(chunks) != 1 {
		t.Fatalf("expected 1 chunk, got %d: %#v", len(chunks), chunks)
	}
	got := chunks[0]
	for _, want := range []string{
		"Part 1: NASA. ... In March 2026,",
		"E S A",
		"C N S A",
		"I L R S",
		"S L S",
		"Lah-votch-keen",
		"Chahng-uh 6",
		"Bye-kuh-noor",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q in preprocessed text, got:\n%s", want, got)
		}
	}
}

func TestSplitSentencesPreservesAbbreviationsAndInitials(t *testing.T) {
	text := "Dr. J. W. Smith met U.S. officials on Jan. 15 vs. Feb. 20 to review Fig. 3. Then the launch proceeded."
	got := splitSentences(text)
	if len(got) != 2 {
		t.Fatalf("expected 2 sentences (without splitting on Dr., J., W., U.S., Jan., vs., Feb., Fig.), got %d: %#v", len(got), got)
	}
	if got[0] != "Dr. J. W. Smith met U.S. officials on Jan. 15 vs. Feb. 20 to review Fig. 3." {
		t.Fatalf("unexpected first sentence: %q", got[0])
	}
	if got[1] != "Then the launch proceeded." {
		t.Fatalf("unexpected second sentence: %q", got[1])
	}
}

func TestPreprocessExpandsMidSentenceAbbreviationsAndEmDashes(t *testing.T) {
	input := "Dr. C. C. Chow and U.S. teams — working vs. legacy systems, e.g., Fig. 3 — succeeded."
	chunks := preprocessTexts(input)
	if len(chunks) != 1 {
		t.Fatalf("expected 1 chunk, got %d: %#v", len(chunks), chunks)
	}
	got := chunks[0]
	for _, want := range []string{
		"Doctor C C Chow",
		"U S teams, working versus legacy systems, for example, Figure 3, succeeded.",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q in preprocessed text, got:\n%s", want, got)
		}
	}
	// Ensure no mid-sentence periods remain before the final sentence period.
	withoutFinalPeriod := strings.TrimSuffix(got, ".")
	if strings.Contains(withoutFinalPeriod, ".") {
		t.Fatalf("expected no mid-sentence periods that could split sherpa-onnx, got: %q", got)
	}
}

func TestPreprocessMLTechPhoneticsTable(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  []string
		avoid []string
	}{
		{
			name:  "AI labs and frontier model families",
			input: "OpenAI, xAI, GenAI, DeepSeek, DeepMind, Qwen, Nemotron, Mixtral, NotebookLM, CrewAI, MistralAI, TogetherAI, ScaleAI, and AssemblyAI shipped updates.",
			want: []string{
				"Open A I", "X A I", "Gen A I", "Deep Seek", "Deep Mind",
				"Kwen", "Nemo-tron", "Mix-trahl", "Notebook L M",
				"Crew A I", "Mistral A I", "Together A I", "Scale A I", "Assembly A I",
			},
		},
		{
			name:  "architecture fine-tuning and quantization",
			input: "LoRA, QLoRA, DoRA, RoPE, MoE, SwiGLU, KV cache, RLHF, RLAIF, DPO, GRPO, FP16, FP8, FP4, BF16, NVFP4, MXFP8, INT8, INT4, GGUF, AWQ, and GPTQ.",
			want: []string{
				"Laura", "Q Laura", "Dora", "rope", "M O E", "Swig-loo", "K V cache",
				"R L H F", "R L A I F", "D P O", "G R P O",
				"F P sixteen", "F P eight", "F P four", "B F sixteen",
				"N V F P four", "M X F P eight", "int eight", "int four",
				"G G U F", "A W Q", "G P T Q",
			},
		},
		{
			name:  "inference runtimes frameworks and data systems",
			input: "vLLM, SGLang, TensorRT, LlamaIndex, LangChain, LangGraph, Pydantic, PyTorch, PyMC, NumPy, SciPy, FastAPI, GraphQL, PostgreSQL, SQLite, pgvector, DuckDB, and ClickHouse.",
			want: []string{
				"V L L M", "S G Lang", "Tensor R T", "Llama Index", "Lang Chain", "Lang Graph",
				"Pie-dantic", "Pie-torch", "Pie M C", "Num-pie", "Sigh-pie", "Fast A P I",
				"Graph Q L", "Postgres Q L", "S Q Lite", "P G vector", "Duck D B", "Click House",
			},
		},
		{
			name:  "silicon cloud publishing and systems",
			input: "NVIDIA, Nvidia, N V I D I A, NVLink, nvLink, NVSwitch, NVMe, NVRAM, NVL72, ASML, TSMC, SRAM, HBM, RDMA, CUDA, ONNX, arXiv, a16z, Substack, GitHub, GitOps, FinOps, DevOps, MLOps, OAuth, gRPC, mTLS, k8s, and k3s.",
			want: []string{
				"Envidia, Envidia, Envidia",
				"N V Link, N V Link",
				"N V Switch", "N V M E", "N V RAM", "N V L 72",
				"A S M L", "T S M C", "S R A M", "H B M", "R D M A",
				"Cooda", "Onyx", "archive", "A sixteen Z", "Sub-stack",
				"Git Hub", "Git Ops", "Fin Ops", "Dev Ops", "M L Ops",
				"Oh Auth", "G R P C", "M T L S", "Kubernetes", "K three S",
			},
			avoid: []string{"NVIDIA", "NVLink", "N V I D I A"},
		},
		{
			name:  "ampersands and show brand pairs",
			input: "Daily Tech & AI Briefing covers R&D, Q&A, M&A, and chips & power.",
			want:  []string{"Daily Tech and A I Briefing", "R and D", "Q and A", "M and A", "chips and power"},
			avoid: []string{"&"},
		},
		{
			name:  "plurals possessives and boundary safety",
			input: "LLMs on GPUs with APIs, SLAs, MoEs, and LoRAs beat OpenAI's, NVIDIA's, and N V I D I A's benchmarks across NVLinks and NVLink's fabric, while flora and explore stay intact; see https://openai.com/nvidia?a=1&b=2.",
			want: []string{
				"L L Ms", "G P U's", "A P I's", "S L A's", "M O E's", "Lauras", "Open A I's", "Envidia's",
				"N V Links", "N V Link's", "flora", "explore",
			},
			avoid: []string{"https://", "a=1", "G P Us", "A P Is", "S L As", "M O Es"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chunks := preprocessTexts(tc.input)
			if len(chunks) == 0 {
				t.Fatalf("expected non-empty chunks for %q", tc.input)
			}
			got := strings.Join(chunks, " ")
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("missing %q in %q", w, got)
				}
			}
			for _, bad := range tc.avoid {
				if strings.Contains(got, bad) {
					t.Errorf("unexpected %q in %q", bad, got)
				}
			}
		})
	}
}

func TestPreprocessEnforcesPhonemeBudgetAfterExpansion(t *testing.T) {
	// Input is ~280 runes before expansion, packed with acronyms/numbers whose
	// expanded spelling and IPA phoneme count would exceed Kokoro's 510-phoneme cap.
	dense := strings.Repeat("NVIDIA NVFP4 MXFP8 NVL72 vLLM GPUs LLMs WWWR ", 14) + "done."
	chunks := preprocessTexts(dense)
	if len(chunks) < 2 {
		t.Fatalf("expected dense acronym input to split across >=2 chunks, got %d (%q)", len(chunks), strings.Join(chunks, "|"))
	}
	for i, c := range chunks {
		if n := utf8.RuneCountInString(c); n > maxChunkRunes {
			t.Fatalf("chunk %d rune count %d > %d", i, n, maxChunkRunes)
		}
		if p := estimatePhonemes(c); p > maxChunkPhonemes {
			t.Fatalf("chunk %d estimated phonemes %d > %d: %q", i, p, maxChunkPhonemes, c)
		}
	}

	// Digit- and symbol-dense financial/telemetry text must also split cleanly below 510 phonemes.
	numeric := strings.Repeat("Revenue hit $1,234,567 (+77.7%) at 98.6° across 777 nodes. ", 4)
	numChunks := preprocessTexts(numeric)
	if len(numChunks) < 2 {
		t.Fatalf("expected digit/symbol-dense text to split across >=2 chunks, got %d (%q)", len(numChunks), strings.Join(numChunks, "|"))
	}
	for i, c := range numChunks {
		if p := estimatePhonemes(c); p > maxChunkPhonemes {
			t.Fatalf("numeric chunk %d estimated phonemes %d > %d: %q", i, p, maxChunkPhonemes, c)
		}
	}
}

func TestPreprocessExternalPhoneticsOverlay(t *testing.T) {
	dir := t.TempDir()
	flatPath := filepath.Join(dir, "phonetics.json")
	if err := os.WriteFile(flatPath, []byte(`{"MyCustomChip": "My Custom Chip", "NVIDIA": "Custom Envidia", "C++": "C plus plus", "C#": "C sharp", ".NET": "dot net"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	entries, err := LoadPhoneticsFile(flatPath)
	if err != nil {
		t.Fatalf("LoadPhoneticsFile flat: %v", err)
	}
	chunks := PreprocessWithOptions("MyCustomChip competes with NVIDIA in C++, C#, and .NET.", PreprocessOptions{Overlay: entries})
	if len(chunks) != 1 {
		t.Fatalf("expected 1 chunk, got %v", chunks)
	}
	for _, want := range []string{"My Custom Chip", "Custom Envidia", "C plus plus", "C sharp", "dot net"} {
		if !strings.Contains(chunks[0].Text, want) {
			t.Fatalf("overlay missing %q in %q", want, chunks[0].Text)
		}
	}

	// Structured overrides JSON with explicit regex + error on invalid regex.
	structPath := filepath.Join(dir, "structured.json")
	if err := os.WriteFile(structPath, []byte(`{"overrides":[{"pattern":"(?i)\\bfoo(\\d+)\\b","replacement":"Foo $1","regex":true}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	sEntries, err := LoadPhoneticsFile(structPath)
	if err != nil {
		t.Fatalf("LoadPhoneticsFile structured: %v", err)
	}
	sChunks := PreprocessWithOptions("Testing Foo42 today.", PreprocessOptions{Overlay: sEntries})
	if len(sChunks) != 1 || !strings.Contains(sChunks[0].Text, "Foo 42") {
		t.Fatalf("structured regex overlay failed: %+v", sChunks)
	}

	if _, err := ParsePhoneticsJSON([]byte(`{"overrides":[{"pattern":"[unclosed","replacement":"x","regex":true}]}`)); err == nil {
		t.Fatal("expected error for invalid overlay regex")
	}

	// Empty wrapper arrays succeed cleanly instead of falling through to flat map parse.
	for _, emptyWrapper := range []string{`{"overrides":[]}`, `{"rules":[]}`, `{"overrides":null}`} {
		got, err := ParsePhoneticsJSON([]byte(emptyWrapper))
		if err != nil || len(got) != 0 {
			t.Fatalf("ParsePhoneticsJSON(%s) = (%v, %v), want empty slice, nil", emptyWrapper, got, err)
		}
	}

	// Strict schema rejects unknown fields, empty replacements, and trailing JSON.
	for _, invalid := range []string{
		`[{"term":"Acme","spoken":"Ack-mee"}]`,
		`{"overrides":[{"term":"Acme","replacement":"Ack-mee","case_insensitive":true}]}`,
		`{"overrides":[],"extra":1}`,
		`{"overrides":[{"term":"Acme","replacement":"   "}]}`,
		`{"Acme":""}`,
		`{"Acme":"Ack-mee"} {"extra":"junk"}`,
	} {
		if _, err := ParsePhoneticsJSON([]byte(invalid)); err == nil {
			t.Fatalf("expected error for invalid phonetics overlay %s", invalid)
		}
	}

	// Non-ASCII Unicode terms match cleanly without dead ASCII \b boundaries.
	uniEntries, err := ParsePhoneticsJSON([]byte(`{
		"Café": "Kah-fay",
		"Über": "Oo-ber",
		"Škoda": "Shko-da",
		"Łódź": "Wooj"
	}`))
	if err != nil {
		t.Fatalf("ParsePhoneticsJSON unicode: %v", err)
	}
	uniChunks := PreprocessWithOptions("Visit café, über drivers in škoda cars near Łódź Łódź.", PreprocessOptions{Overlay: uniEntries})
	if len(uniChunks) != 1 {
		t.Fatalf("expected 1 chunk, got %+v", uniChunks)
	}
	for _, want := range []string{"Kah-fay", "Oo-ber", "Shko-da", "Wooj Wooj"} {
		if !strings.Contains(uniChunks[0].Text, want) {
			t.Fatalf("unicode overlay missing %q in %q", want, uniChunks[0].Text)
		}
	}
}

func TestPreprocessInlineChapterMarkersSplitAndPreserveTitles(t *testing.T) {
	script := `[CHAPTER: Intro & NVIDIA Overview]
Welcome to the daily tech briefing.

[CHAPTER: Deep Dive on vLLM]
Today we examine vLLM throughput and NVLink scaling.
`
	chunks := PreprocessWithOptions(script, PreprocessOptions{})
	if len(chunks) != 2 {
		t.Fatalf("expected 2 chapter-bounded chunks, got %d: %+v", len(chunks), chunks)
	}
	if chunks[0].ChapterTitle != "Intro & NVIDIA Overview" {
		t.Fatalf("chapter 0 title = %q", chunks[0].ChapterTitle)
	}
	if !chunks[0].ParagraphBreak {
		t.Fatal("expected ParagraphBreak=true before next chapter")
	}
	if chunks[1].ChapterTitle != "Deep Dive on vLLM" {
		t.Fatalf("chapter 1 title = %q", chunks[1].ChapterTitle)
	}
	for i, c := range chunks {
		if strings.Contains(c.Text, "CHAPTER") || strings.Contains(c.Text, "[") {
			t.Fatalf("chunk %d leaked chapter marker: %q", i, c.Text)
		}
	}
	if !strings.Contains(chunks[1].Text, "V L L M") || !strings.Contains(chunks[1].Text, "N V Link") {
		t.Fatalf("expected phonetics applied to spoken body: %q", chunks[1].Text)
	}
}

func TestPreprocessKeepsTextAroundAngleBracketsAndYears(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "same_line_angle", in: "p50 <p99 and >2x", want: "p50 <p99 and >2x"},
		{name: "math_no_space", in: "If a<b and b>c", want: "If a<b and b>c"},
		{name: "allowlisted_name_without_attr", in: "If a<s and s>c", want: "If a<s and s>c"},
		{name: "generics", in: "Map<String, List<Int>>", want: "Map<String, List<Int>>"},
		{name: "uppercase_single_letter_generics", in: "List<S>, Option<P>, Box<W>", want: "List<S>, Option<P>, Box<W>"},
		{name: "closing_tag_with_attr", in: `</speak x="1">Hi`, want: `</speak x="1">Hi`},
		{name: "multiline_open_tag", in: "<speak\nversion=\"1.1\">Hi</speak>", want: "<speak version=\"1.1\">Hi"},
		{name: "escaped_ssml", in: "Use &lt;speak&gt; tags.", want: "Use <speak> tags."},
		{name: "escaped_chapter_literal", in: "Literal &#91;CHAPTER: Fake&#93; text.", want: "Literal [CHAPTER: Fake] text."},
		{name: "wrapped_year", in: "2025. Next sentence", want: "2025. Next sentence"},
		{name: "wrapped_year_line2", in: "Shipped in late\n2025. Next sentence", want: "Shipped in late 2025. Next sentence"},
		{name: "ordered_list_1_and_2_digits", in: "1. First item.\n12. Twelfth item.", want: "First item. Twelfth item."},
		{name: "valid_ssml_attrs", in: `<prosody rate='fast' pitch="+2st">Go</prosody>`, want: "Go"},
		{name: "valid_ssml_vendor_hyphen_and_token", in: `<mstts:express-as style="cheerful">Hi</mstts:express-as> <amazon:auto-breaths/> <token>now.</token>`, want: "Hi now."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chunks := preprocessTexts(tc.in)
			if len(chunks) != 1 || chunks[0] != tc.want {
				t.Fatalf("got %q, want [%q]", chunks, tc.want)
			}
		})
	}

	t.Run("cross_chapter_angle", func(t *testing.T) {
		script := "goal was <p99 under ten ms.\n\n[CHAPTER: Mid]\n\nnow >2x the old baseline."
		chunks := PreprocessWithOptions(script, PreprocessOptions{})
		if len(chunks) != 2 {
			t.Fatalf("expected 2 chunks, got %d: %+v", len(chunks), chunks)
		}
		if chunks[0].ChapterTitle != "" || chunks[0].Text != "goal was <p99 under ten ms." {
			t.Fatalf("chunk 0 = %+v", chunks[0])
		}
		if chunks[1].ChapterTitle != "Mid" || chunks[1].Text != "now >2x the old baseline." {
			t.Fatalf("chunk 1 = %+v", chunks[1])
		}
	})

	t.Run("chapter_title_entities_and_leading_ssml", func(t *testing.T) {
		chunks := PreprocessWithOptions("<speak>[CHAPTER: Q&amp;A <emphasis>Live</emphasis>] Hello.</speak>", PreprocessOptions{})
		if len(chunks) != 1 {
			t.Fatalf("expected 1 chunk, got %d: %+v", len(chunks), chunks)
		}
		if chunks[0].ChapterTitle != "Q&A Live" || chunks[0].Text != "Hello." {
			t.Fatalf("chunk 0 = %+v", chunks[0])
		}
	})
}
