package update

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mxpv/podsync/pkg/db"
	"github.com/mxpv/podsync/pkg/feed"
	"github.com/mxpv/podsync/pkg/fs"
	"github.com/mxpv/podsync/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecordExtensionsAfterFormatChange(t *testing.T) {
	ctx := context.Background()

	storage, err := db.NewBadger(&db.Config{Dir: t.TempDir()})
	require.NoError(t, err)
	defer storage.Close()

	dataDir := t.TempDir()
	files, err := fs.NewLocal(dataDir, false, false)
	require.NoError(t, err)

	// The feed was mp3 and is now m4a
	cfg := &feed.Config{
		ID:           "test",
		Format:       model.FormatCustom,
		CustomFormat: feed.CustomFormat{YouTubeDLFormat: "bestaudio[ext=m4a]", Extension: "m4a"},
	}

	require.NoError(t, storage.AddFeed(ctx, cfg.ID, &model.Feed{
		ID: cfg.ID,
		Episodes: []*model.Episode{
			{ID: "old", Status: model.EpisodeDownloaded},
			{ID: "new", Status: model.EpisodeDownloaded},
			{ID: "missing", Status: model.EpisodeDownloaded},
			{ID: "cleaned", Status: model.EpisodeCleaned},
			{ID: "recorded", Status: model.EpisodeDownloaded, Extension: "mp4"},
		},
	}))

	require.NoError(t, os.MkdirAll(filepath.Join(dataDir, cfg.ID), 0755))
	for _, name := range []string{"old.mp3", "new.m4a", "recorded.m4a"} {
		require.NoError(t, os.WriteFile(filepath.Join(dataDir, cfg.ID, name), []byte("x"), 0644))
	}

	manager := &Manager{db: storage, fs: files}
	require.NoError(t, manager.recordExtensions(ctx, cfg))

	expected := map[string]string{
		"old":      "mp3",
		"new":      "m4a",
		"missing":  "",
		"cleaned":  "",
		"recorded": "mp4", // Already recorded, not touched
	}
	for id, ext := range expected {
		episode, err := storage.GetEpisode(ctx, cfg.ID, id)
		require.NoError(t, err)
		assert.Equal(t, ext, episode.Extension, id)
	}

	old, err := storage.GetEpisode(ctx, cfg.ID, "old")
	require.NoError(t, err)
	assert.Equal(t, "old.mp3", feed.EpisodeName(cfg, old))
}
