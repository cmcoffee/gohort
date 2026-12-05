package admin

// Checking that the embedder tells texts apart.
//
// An embedder can answer every request with a vector of the right size and
// still be useless. llama.cpp serving Qwen3-Embedding pooled on the FIRST
// token, which every query shares once the query instruction is prepended:
// every query came back with the same vector, the agent pointers named the
// same two agents at 0.98 and 0.96 on every turn for four days, and memory,
// knowledge and recall ranked by chance. The Test said OK throughout, and
// nothing in gohort's own settings changed, so nothing looked.
//
// The probe is four short texts: two unrelated questions, and a page that
// answers one of them beside one that answers neither. Two failures are
// named: the questions coming back as one vector, and the question scoring
// no closer to its answer than to the unrelated page. Healthy models, the
// built-in one included, clear both by a wide margin; the thresholds leave
// room for models whose unrelated texts sit high (e5 runs near 0.7).
//
// It runs where the embedder is chosen (Test, Save) and in the background
// every few hours, because the server can change under an unchanged setting.

import (
	"context"
	"fmt"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/notices"
)

const (
	embedProbeQuestion  = "How do I reset a forgotten password?"
	embedProbeOther     = "What will the weather be in Tokyo tomorrow?"
	embedProbeAnswer    = "Resetting your password: open Settings, choose Account, select Forgot password, and follow the link in the email."
	embedProbeUnrelated = "Banana bread: mash three ripe bananas, stir in flour, sugar and melted butter, and bake for an hour."

	// embedSameVector is the similarity at which two unrelated questions are
	// taken to be one vector.
	embedSameVector = 0.99
	// embedMinMargin is how much closer the question must sit to its answer
	// than to the unrelated page.
	embedMinMargin = 0.05
)

// embedderProblem embeds the probe with the live embedding config, queries
// and documents each with their own prefix, and says what is wrong with the
// vectors: "" when they tell the texts apart. dims is the vector size. err is
// an embed that failed, which says the embedder did not answer and nothing
// about its vectors.
func embedderProblem(ctx context.Context) (problem string, dims int, err error) {
	question, err := Embed(ctx, embedProbeQuestion)
	if err != nil {
		return "", 0, err
	}
	other, err := Embed(ctx, embedProbeOther)
	if err != nil {
		return "", 0, err
	}
	answer, err := EmbedDocument(ctx, embedProbeAnswer)
	if err != nil {
		return "", 0, err
	}
	unrelated, err := EmbedDocument(ctx, embedProbeUnrelated)
	if err != nil {
		return "", 0, err
	}
	dims = len(question)
	if same := Cosine(question, other); same >= embedSameVector {
		return fmt.Sprintf("Two unrelated questions came back as the same vector (similarity %.2f), so every search matches the same things. "+
			"The server is most likely pooling on the first token, which every query shares once the query instruction is added: "+
			"Qwen3-Embedding on llama.cpp needs llama-server started with --pooling last.", same), dims, nil
	}
	near, far := Cosine(question, answer), Cosine(question, unrelated)
	if near-far < embedMinMargin {
		return fmt.Sprintf("The vectors do not tell related text from unrelated: a question about resetting a password scored %.2f against a page on resetting passwords "+
			"and %.2f against a banana bread recipe, so search ranks by chance. "+
			"Check the server's pooling (Qwen3-Embedding on llama.cpp needs --pooling last) and the query and document prefixes.", near, far), dims, nil
	}
	return "", dims, nil
}

// embedCheckFirst is how long after start the background check first runs,
// once the embedder has had time to come up; embedCheckEvery is how often it
// runs after that.
const (
	embedCheckFirst = 2 * time.Minute
	embedCheckEvery = 6 * time.Hour
)

var embedCheckOnce sync.Once

// startEmbedderCheck runs the probe in the background for the life of the
// process. Started once, from RegisterRoutes.
func startEmbedderCheck() {
	embedCheckOnce.Do(func() {
		go func() {
			t := time.NewTimer(embedCheckFirst)
			broken := ""
			for range t.C {
				broken = checkEmbedderOnce(context.Background(), broken)
				t.Reset(embedCheckEvery)
			}
		}()
	})
}

// checkEmbedderOnce runs the probe against the live embedder and returns its
// problem, "" when healthy. was is the last run's: the administrators are told
// when it turns from healthy to broken, once, and the log says when it
// recovers. An embedder that is off, still downloading or not answering is
// skipped and keeps the last result, since those are not this check's to
// report.
func checkEmbedderOnce(ctx context.Context, was string) string {
	cfg := GetEmbeddingConfig()
	if !cfg.Enabled || cfg.Provider == "" || (cfg.Provider == EmbeddingProviderBuiltin && !BuiltinEmbedderReady()) {
		return was
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	problem, _, err := embedderProblem(ctx)
	if err != nil {
		Debug("[embed] background check skipped: the embedder did not answer: %v", err)
		return was
	}
	switch {
	case problem != "" && was == "":
		Log("[embed] WARNING: the embedder answers, but its vectors are wrong: %s", problem)
		tellAdminsEmbedderBroken(problem)
	case problem == "" && was != "":
		Log("[embed] the embedder tells texts apart again")
	}
	return problem
}

// tellAdminsEmbedderBroken puts the problem on every administrator's bell.
func tellAdminsEmbedderBroken(problem string) {
	if RootDB == nil || AuthDB == nil {
		return
	}
	for _, u := range AuthListUsers(AuthDB()) {
		if !u.Admin {
			continue
		}
		notices.Record(RootDB, notices.Notice{
			Owner: u.Username,
			Kind:  notices.KindReport,
			Title: "Search is not working: the embedder's vectors do not tell texts apart",
			Body: problem + " gohort checks this every few hours. Once the embedding server is fixed, re-embed what is stored: " +
				"Maintenance, Vector index, Re-embed EVERY chunk.",
		})
	}
}
