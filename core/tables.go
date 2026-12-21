package core

// Centralized database table names. All packages should reference these
// constants rather than re-declaring or hard-coding the underlying strings,
// so a typo is a compile error rather than a silent miss in kvlite.
const (
	LLMTable         = "llm_config"
	LeadLLMTable     = "lead_llm_config"
	JudgeLLMTable    = "judge_llm_config" // the Check Map's switches and mode; once the Offload model's (retired), still lent to peers
	MailTable        = "mail_config"
	SearchTable      = "search_config"
	ImageTable       = "image_config"
	EmbeddingTable   = "embedding_config"  // endpoint + model for vector-DB ingestion
	EmbeddedChunks   = "embedded_chunks"   // stored per-chunk vectors keyed by chunk ID
	TranscribeTable  = "transcribe_config" // endpoint + model for audio transcription (STT)
	BrowseTable      = "browse_config"     // where page rendering happens: locally, or on a peer
	RoutingTable     = "llm_routing"
	WebTable         = "web_config"
	AuthTable        = "auth_config"
	AuthSessionTable = "auth_sessions"
	AuthResetTable   = "auth_reset_tokens"
	NetworkTable     = "network_config"
)
