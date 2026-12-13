package update

import (
	"context"
	"testing"

	"github.com/mxpv/podsync/pkg/db"
	"github.com/mxpv/podsync/pkg/feed"
	"github.com/mxpv/podsync/pkg/model"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFetchEpisodesLogsSummary(t *testing.T) {
	ctx := context.Background()

	storage, err := db.NewBadger(&db.Config{Dir: t.TempDir()})
	require.NoError(t, err)
	defer storage.Close()

	cfg := &feed.Config{ID: "test", PageSize: 1, Filters: feed.Filters{Title: "keep"}}
	require.NoError(t, storage.AddFeed(ctx, cfg.ID, &model.Feed{
		ID: cfg.ID,
		Episodes: []*model.Episode{
			{ID: "downloaded", Title: "keep", Status: model.EpisodeDownloaded},
			{ID: "filtered", Title: "drop", Status: model.EpisodeNew},
			{ID: "new-1", Title: "keep", Status: model.EpisodeNew},
			{ID: "new-2", Title: "keep", Status: model.EpisodeNew},
		},
	}))

	hook := logtest.NewGlobal()
	defer hook.Reset()

	manager := &Manager{db: storage}
	list, err := manager.fetchEpisodes(ctx, cfg, map[string]struct{}{"downloaded": {}, "filtered": {}, "new-1": {}, "new-2": {}})
	require.NoError(t, err)
	require.Len(t, list, 1)

	summary := hook.LastEntry()
	require.NotNil(t, summary)
	assert.Equal(t, "episodes to download", summary.Message)
	assert.Equal(t, 1, summary.Data["queued"])
	assert.Equal(t, 1, summary.Data["already_downloaded"])
	assert.Equal(t, 1, summary.Data["filtered_out"])
	assert.Equal(t, 1, summary.Data["over_page_size"])
}

func TestFetchEpisodesLogsOnlyFetchedDownloads(t *testing.T) {
	ctx := context.Background()

	storage, err := db.NewBadger(&db.Config{Dir: t.TempDir()})
	require.NoError(t, err)
	defer storage.Close()

	cfg := &feed.Config{ID: "test", PageSize: 10}
	require.NoError(t, storage.AddFeed(ctx, cfg.ID, &model.Feed{
		ID: cfg.ID,
		Episodes: []*model.Episode{
			{ID: "fetched-downloaded", Status: model.EpisodeDownloaded},
			{ID: "old-downloaded", Status: model.EpisodeDownloaded},
			{ID: "old-cleaned", Status: model.EpisodeCleaned},
			{ID: "fetched-new", Status: model.EpisodeNew},
		},
	}))
	fetched := map[string]struct{}{"fetched-downloaded": {}, "fetched-new": {}}

	hook := logtest.NewGlobal()
	defer hook.Reset()

	manager := &Manager{db: storage}
	list, err := manager.fetchEpisodes(ctx, cfg, fetched)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "fetched-new", list[0].ID)

	var skipped []any
	for _, entry := range hook.AllEntries() {
		if entry.Message == "skipping due to already downloaded" {
			skipped = append(skipped, entry.Data["episode_id"])
		}
	}
	assert.Equal(t, []any{"fetched-downloaded"}, skipped)

	summary := hook.LastEntry()
	require.NotNil(t, summary)
	assert.Equal(t, "episodes to download", summary.Message)
	assert.Equal(t, 1, summary.Data["already_downloaded"])
	assert.Equal(t, 2, summary.Data["older_in_db"])
	assert.Equal(t, 1, summary.Data["queued"])
}
