package store

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tvaroska/podcaster/internal/episode"
	"github.com/tvaroska/podcaster/internal/podcast"
)

const (
	firestoreCollection        = "episodes"
	firestorePodcastCollection = "podcasts"
)

type Firestore struct {
	client *firestore.Client
}

func OpenFirestore(ctx context.Context, project string) (*Firestore, error) {
	client, err := firestore.NewClient(ctx, project)
	if err != nil {
		return nil, fmt.Errorf("firestore client: %w", err)
	}
	return &Firestore{client: client}, nil
}

type fsDoc struct {
	ID              string            `firestore:"id"`
	PodcastID       string            `firestore:"podcast_id"`
	Title           string            `firestore:"title"`
	Description     string            `firestore:"description"`
	ScriptText      string            `firestore:"script_text"`
	Category        string            `firestore:"category"`
	VoiceID         string            `firestore:"voice_id"`
	ImageURL        string            `firestore:"image_url"`
	Chapters        []episode.Chapter `firestore:"chapters,omitempty"`
	Status          string            `firestore:"status"`
	AudioURI        string            `firestore:"audio_gcs_uri"`
	DurationSeconds float64           `firestore:"duration_seconds"`
	FileSizeBytes   int64             `firestore:"file_size_bytes"`
	ContentType     string            `firestore:"content_type"`
	ErrorMessage    string            `firestore:"error_message"`
	DispatchCount   int               `firestore:"dispatch_count"`
	CreatedAt       time.Time         `firestore:"created_at"`
	ClaimedAt       *time.Time        `firestore:"claimed_at,omitempty"`
	PublishedAt     *time.Time        `firestore:"published_at"`
}

func toDoc(ep *episode.Episode) fsDoc {
	var claimed *time.Time
	if ep.ClaimedAt != nil {
		t := ep.ClaimedAt.UTC()
		claimed = &t
	}
	var pub *time.Time
	if ep.PublishedAt != nil {
		t := ep.PublishedAt.UTC()
		pub = &t
	}
	var chapters []episode.Chapter
	if len(ep.Chapters) > 0 {
		chapters = append([]episode.Chapter(nil), ep.Chapters...)
	}
	return fsDoc{
		ID:              ep.ID,
		PodcastID:       ep.PodcastID,
		Title:           ep.Title,
		Description:     ep.Description,
		ScriptText:      ep.ScriptText,
		Category:        ep.Category,
		VoiceID:         ep.VoiceID,
		ImageURL:        ep.ImageURL,
		Chapters:        chapters,
		Status:          string(ep.Status),
		AudioURI:        ep.AudioURI,
		DurationSeconds: ep.DurationSeconds,
		FileSizeBytes:   ep.FileSizeBytes,
		ContentType:     ep.ContentType,
		ErrorMessage:    ep.ErrorMessage,
		DispatchCount:   ep.DispatchCount,
		CreatedAt:       ep.CreatedAt.UTC(),
		ClaimedAt:       claimed,
		PublishedAt:     pub,
	}
}

func fromDoc(d fsDoc) *episode.Episode {
	var claimed *time.Time
	if d.ClaimedAt != nil {
		t := d.ClaimedAt.UTC()
		claimed = &t
	}
	var pub *time.Time
	if d.PublishedAt != nil {
		t := d.PublishedAt.UTC()
		pub = &t
	}
	var chapters []episode.Chapter
	if len(d.Chapters) > 0 {
		chapters = append([]episode.Chapter(nil), d.Chapters...)
	}
	return &episode.Episode{
		ID:              d.ID,
		PodcastID:       d.PodcastID,
		Title:           d.Title,
		Description:     d.Description,
		ScriptText:      d.ScriptText,
		Category:        d.Category,
		VoiceID:         d.VoiceID,
		ImageURL:        d.ImageURL,
		Chapters:        chapters,
		Status:          episode.Status(d.Status),
		AudioURI:        d.AudioURI,
		DurationSeconds: d.DurationSeconds,
		FileSizeBytes:   d.FileSizeBytes,
		ContentType:     d.ContentType,
		ErrorMessage:    d.ErrorMessage,
		DispatchCount:   d.DispatchCount,
		CreatedAt:       d.CreatedAt.UTC(),
		ClaimedAt:       claimed,
		PublishedAt:     pub,
	}
}

// validFirestoreDocID enforces Firestore's documented document-ID rules so malformed IDs
// never fail with gRPC InvalidArgument/UTF-8 errors or cross into subcollection paths.
func validFirestoreDocID(id string) bool {
	if id == "" || id == "." || id == ".." || len(id) > 1500 || !utf8.ValidString(id) {
		return false
	}
	if strings.ContainsRune(id, '/') {
		return false
	}
	if len(id) >= 4 && strings.HasPrefix(id, "__") && strings.HasSuffix(id, "__") {
		return false
	}
	return true
}

func (s *Firestore) col() *firestore.CollectionRef {
	return s.client.Collection(firestoreCollection)
}

func (s *Firestore) Create(ctx context.Context, ep *episode.Episode) error {
	if !validFirestoreDocID(ep.ID) {
		return fmt.Errorf("invalid firestore document id")
	}
	_, err := s.col().Doc(ep.ID).Create(ctx, toDoc(ep))
	if status.Code(err) == codes.AlreadyExists {
		return ErrAlreadyExists
	}
	return err
}

func (s *Firestore) Get(ctx context.Context, id string) (*episode.Episode, error) {
	if !validFirestoreDocID(id) {
		return nil, ErrNotFound
	}
	snap, err := s.col().Doc(id).Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var d fsDoc
	if err := snap.DataTo(&d); err != nil {
		return nil, err
	}
	return fromDoc(d), nil
}

func (s *Firestore) List(ctx context.Context, f episode.ListFilter) ([]*episode.Episode, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	} else if limit > 100 {
		limit = 100
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}
	q := s.col().Query
	if f.OnlyDefault {
		q = q.Where("podcast_id", "==", "")
	} else if f.PodcastID != "" {
		q = q.Where("podcast_id", "==", f.PodcastID)
	}
	if f.Status != "" {
		q = q.Where("status", "==", string(normalizeStatus(f.Status)))
	} else if len(f.Statuses) == 1 {
		q = q.Where("status", "==", string(normalizeStatus(f.Statuses[0])))
	} else if len(f.Statuses) > 1 {
		vals := make([]string, len(f.Statuses))
		for i, st := range f.Statuses {
			vals[i] = string(normalizeStatus(st))
		}
		q = q.Where("status", "in", vals)
	}
	q = q.OrderBy("created_at", firestore.Desc)
	// When filtering on the cancelled: error prefix, stream without Firestore
	// Limit/Offset so matching rows behind newer siblings are never dropped.
	if f.Cancelled == nil {
		q = q.Limit(limit)
		if offset > 0 {
			q = q.Offset(offset)
		}
	}
	iter := q.Documents(ctx)
	defer iter.Stop()
	var out []*episode.Episode
	skipped := 0
	for {
		snap, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		var d fsDoc
		if err := snap.DataTo(&d); err != nil {
			return nil, err
		}
		ep := fromDoc(d)
		if f.OnlyDefault && ep.PodcastID != "" {
			continue
		}
		if f.Cancelled != nil {
			if episode.IsCancelledMessage(ep.ErrorMessage) != *f.Cancelled {
				continue
			}
			if skipped < offset {
				skipped++
				continue
			}
		}
		out = append(out, ep)
		if f.Cancelled != nil && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (s *Firestore) Update(ctx context.Context, ep *episode.Episode) error {
	if !validFirestoreDocID(ep.ID) {
		return ErrNotFound
	}
	ref := s.col().Doc(ep.ID)
	return s.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(ref)
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return ErrNotFound
			}
			return err
		}
		var existing fsDoc
		if err := snap.DataTo(&existing); err != nil {
			return err
		}
		doc := toDoc(ep)
		if !existing.CreatedAt.IsZero() {
			doc.CreatedAt = existing.CreatedAt.UTC()
		}
		return tx.Set(ref, doc)
	})
}

func (s *Firestore) MutateEpisode(ctx context.Context, id string, fn func(ep *episode.Episode) error) (*episode.Episode, error) {
	if !validFirestoreDocID(id) {
		return nil, ErrNotFound
	}
	ref := s.col().Doc(id)
	var out *episode.Episode
	err := s.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		out = nil
		snap, err := tx.Get(ref)
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return ErrNotFound
			}
			return err
		}
		var existing fsDoc
		if err := snap.DataTo(&existing); err != nil {
			return err
		}
		ep := fromDoc(existing)
		origID := ep.ID
		origCreatedAt := ep.CreatedAt
		if err := fn(ep); err != nil {
			out = fromDoc(existing)
			return err
		}
		ep.ID = origID
		ep.CreatedAt = origCreatedAt
		doc := toDoc(ep)
		if !existing.CreatedAt.IsZero() {
			doc.CreatedAt = existing.CreatedAt.UTC()
		}
		out = fromDoc(doc)
		return tx.Set(ref, doc)
	})
	return out, err
}

func (s *Firestore) CompareAndSwapStatus(ctx context.Context, id string, from, to episode.Status) (*episode.Episode, error) {
	if !validFirestoreDocID(id) {
		return nil, ErrNotFound
	}
	ref := s.col().Doc(id)
	var out *episode.Episode
	err := s.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		out = nil
		snap, err := tx.Get(ref)
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return ErrNotFound
			}
			return err
		}
		var d fsDoc
		if err := snap.DataTo(&d); err != nil {
			return err
		}
		if episode.Status(d.Status) != from {
			out = fromDoc(d)
			return ErrConflict
		}
		d.Status = string(to)
		if to == episode.StatusProcessing {
			now := time.Now().UTC()
			d.ClaimedAt = &now
		}
		out = fromDoc(d)
		return tx.Set(ref, d)
	})
	return out, err
}

func (s *Firestore) Ping(ctx context.Context) error {
	_, err := s.col().Limit(1).Documents(ctx).GetAll()
	return err
}

type fsPodcastDoc struct {
	ID          string    `firestore:"id"`
	Title       string    `firestore:"title"`
	Description string    `firestore:"description"`
	Author      string    `firestore:"author"`
	ImageURL    string    `firestore:"image_url"`
	Username    string    `firestore:"username"`
	Password    string    `firestore:"password"`
	Token       string    `firestore:"token"`
	SubmitKey   string    `firestore:"submit_key"`
	CreatedAt   time.Time `firestore:"created_at"`
}

func toPodcastDoc(p *podcast.Podcast) fsPodcastDoc {
	return fsPodcastDoc{
		ID: p.ID, Title: p.Title, Description: p.Description, Author: p.Author,
		ImageURL: p.ImageURL, Username: p.Username, Password: p.Password, Token: p.Token,
		SubmitKey: p.SubmitKey, CreatedAt: p.CreatedAt.UTC(),
	}
}

func (s *Firestore) podcasts() *firestore.CollectionRef {
	return s.client.Collection(firestorePodcastCollection)
}

func (s *Firestore) CreatePodcast(ctx context.Context, p *podcast.Podcast) error {
	if !validFirestoreDocID(p.ID) {
		return fmt.Errorf("invalid firestore document id")
	}
	_, err := s.podcasts().Doc(p.ID).Create(ctx, toPodcastDoc(p))
	if status.Code(err) == codes.AlreadyExists {
		return ErrAlreadyExists
	}
	return err
}

func (s *Firestore) GetPodcast(ctx context.Context, id string) (*podcast.Podcast, error) {
	if !validFirestoreDocID(id) {
		return nil, ErrNotFound
	}
	snap, err := s.podcasts().Doc(id).Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var d fsPodcastDoc
	if err := snap.DataTo(&d); err != nil {
		return nil, err
	}
	return podcastFromDoc(d), nil
}

func (s *Firestore) ListPodcasts(ctx context.Context) ([]*podcast.Podcast, error) {
	iter := s.podcasts().OrderBy("created_at", firestore.Desc).Documents(ctx)
	defer iter.Stop()
	var out []*podcast.Podcast
	for {
		snap, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		var d fsPodcastDoc
		if err := snap.DataTo(&d); err != nil {
			return nil, err
		}
		out = append(out, podcastFromDoc(d))
	}
	return out, nil
}

func (s *Firestore) UpdatePodcast(ctx context.Context, p *podcast.Podcast) error {
	if !validFirestoreDocID(p.ID) {
		return ErrNotFound
	}
	ref := s.podcasts().Doc(p.ID)
	return s.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(ref)
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return ErrNotFound
			}
			return err
		}
		var existing fsPodcastDoc
		if err := snap.DataTo(&existing); err != nil {
			return err
		}
		doc := toPodcastDoc(p)
		if !existing.CreatedAt.IsZero() {
			doc.CreatedAt = existing.CreatedAt.UTC()
		}
		return tx.Set(ref, doc)
	})
}

func (s *Firestore) MutatePodcast(ctx context.Context, id string, fn func(p *podcast.Podcast) error) (*podcast.Podcast, error) {
	if !validFirestoreDocID(id) {
		return nil, ErrNotFound
	}
	ref := s.podcasts().Doc(id)
	var out *podcast.Podcast
	err := s.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		out = nil
		snap, err := tx.Get(ref)
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return ErrNotFound
			}
			return err
		}
		var existing fsPodcastDoc
		if err := snap.DataTo(&existing); err != nil {
			return err
		}
		p := podcastFromDoc(existing)
		origID := p.ID
		origCreatedAt := p.CreatedAt
		if err := fn(p); err != nil {
			out = podcastFromDoc(existing)
			return err
		}
		p.ID = origID
		p.CreatedAt = origCreatedAt
		doc := toPodcastDoc(p)
		if !existing.CreatedAt.IsZero() {
			doc.CreatedAt = existing.CreatedAt.UTC()
		}
		out = podcastFromDoc(doc)
		return tx.Set(ref, doc)
	})
	return out, err
}

func (s *Firestore) GetPodcastBySubmitKey(ctx context.Context, submitKey string) (*podcast.Podcast, error) {
	submitKey = strings.TrimSpace(submitKey)
	if submitKey == "" {
		return nil, ErrNotFound
	}
	iter := s.podcasts().Where("submit_key", "==", submitKey).Limit(1).Documents(ctx)
	defer iter.Stop()
	snap, err := iter.Next()
	if err == iterator.Done {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var d fsPodcastDoc
	if err := snap.DataTo(&d); err != nil {
		return nil, err
	}
	return podcastFromDoc(d), nil
}

func podcastFromDoc(d fsPodcastDoc) *podcast.Podcast {
	return &podcast.Podcast{
		ID: d.ID, Title: d.Title, Description: d.Description, Author: d.Author,
		ImageURL: d.ImageURL, Username: d.Username, Password: d.Password, Token: d.Token,
		SubmitKey: d.SubmitKey, CreatedAt: d.CreatedAt.UTC(),
	}
}

func (s *Firestore) Close() error {
	return s.client.Close()
}
