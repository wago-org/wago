// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

package version

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/wago-org/wago/cli/internal/tui"
	"github.com/wago-org/wago/internal/wagopaths"
)

type remoteRelease struct {
	TagName         string `json:"tag_name"`
	TargetCommitish string `json:"target_commitish"`
	PublishedAt     string `json:"published_at"`
	Draft           bool   `json:"draft"`
	Prerelease      bool   `json:"prerelease"`
}

type remoteCommit struct {
	SHA    string `json:"sha"`
	Commit struct {
		Author struct {
			Date string `json:"date"`
		} `json:"author"`
		Committer struct {
			Date string `json:"date"`
		} `json:"committer"`
	} `json:"commit"`
}

// isRollingChannel reports whether ver names a rolling release channel rather
// than a pinned, immutable version.
func isRollingChannel(ver string) bool { return rollingChannels[ver] }

// channelRelease returns the moving channel represented by an immutable SemVer
// tag, if any.
func channelRelease(tag string) string {
	version, prerelease, found := strings.Cut(strings.ToLower(strings.TrimSpace(tag)), "-")
	if !found || !validReleaseCore(version) {
		return ""
	}
	channel, identity, found := strings.Cut(prerelease, ".")
	if !found || !rollingChannels[channel] {
		return ""
	}
	switch channel {
	case "beta":
		if number, ok := ParseNumeric(identity); !ok || number < 0 || (len(identity) > 1 && identity[0] == '0') {
			return ""
		}
	case "canary":
		if !strings.HasPrefix(identity, "g") || !validShortCommitSHA(strings.TrimPrefix(identity, "g")) {
			return ""
		}
	}
	return channel
}

func validShortCommitSHA(sha string) bool {
	if len(sha) != 7 {
		return false
	}
	for _, char := range sha {
		if !strings.ContainsRune("0123456789abcdef", char) {
			return false
		}
	}
	return true
}

func validReleaseCore(tag string) bool {
	parts := strings.Split(strings.TrimPrefix(tag, "v"), ".")
	if len(parts) != 3 || !strings.HasPrefix(tag, "v") {
		return false
	}
	for _, part := range parts {
		if _, ok := ParseNumeric(part); !ok || (len(part) > 1 && part[0] == '0') {
			return false
		}
	}
	return true
}

func stableReleaseTag(tag string) bool {
	return validReleaseCore(strings.ToLower(strings.TrimSpace(tag)))
}

// publishedStableRelease accepts only Wago's canonical remote spelling. The
// required v keeps a discovered tag on the same identity as numeric CLI
// shorthand ("1.2.3"), which is intentionally resolved as "v1.2.3".
func publishedStableRelease(tag string) bool {
	return strings.HasPrefix(tag, "v") && tag == strings.TrimSpace(tag) && tag == strings.ToLower(tag) && stableReleaseTag(tag)
}

// publishedChannelRelease validates remote metadata before the tolerant
// channel parser is used. The parser remains lenient for legacy local stamps,
// but GitHub tags must use their canonical lowercase, whitespace-free form.
func publishedChannelRelease(tag string) string {
	if tag == "" || tag != strings.TrimSpace(tag) || tag != strings.ToLower(tag) {
		return ""
	}
	return channelRelease(tag)
}

func channelReleaseNames(tags []string, channel string) []string {
	names := make([]string, 0, len(tags))
	seen := make(map[string]bool, len(tags))
	for _, tag := range tags {
		if channelRelease(tag) == channel && !seen[tag] {
			names = append(names, tag)
			seen[tag] = true
		}
	}
	return names
}

func stableReleaseNames(tags []string) []string {
	names := make([]string, 0, len(tags))
	seen := make(map[string]bool, len(tags))
	for _, tag := range tags {
		if tag == "" || isRollingChannel(tag) || channelRelease(tag) != "" {
			continue
		}
		name := tag
		if !strings.HasPrefix(name, "v") {
			name = "v" + name
		}
		if !stableReleaseTag(name) {
			continue
		}
		if !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	sort.Slice(names, func(i, j int) bool { return Compare(names[i], names[j]) > 0 })
	return names
}

func releasePickerItems(releases []remoteRelease, channel string, now time.Time) []tui.Item {
	items := make([]tui.Item, 0, len(releases))
	for _, release := range releases {
		if release.Draft {
			continue
		}
		if channel == "" {
			if release.Prerelease || !publishedStableRelease(release.TagName) {
				continue
			}
		} else if publishedChannelRelease(release.TagName) != channel {
			continue
		}
		// Format only after validating externally supplied metadata. Besides
		// avoiding misleading choices, this prevents malformed canary tags from
		// reaching label code that expects a canonical commit suffix.
		label := releasePickerLabel(release.TagName)
		value := release.TagName
		if channel != "" {
			var canonical bool
			value, canonical = canonicalRollingRelease(release)
			if !canonical {
				continue
			}
		}
		items = append(items, tui.Item{
			Label:       label,
			Description: releasePickerDescription(release, now),
			Value:       value,
		})
	}
	if channel == "" {
		sort.SliceStable(items, func(i, j int) bool { return Compare(items[i].Label, items[j].Label) > 0 })
		// GitHub should return each tag once, but compact duplicate metadata in
		// place so the picker never presents two indistinguishable choices.
		unique := items[:0]
		for _, item := range items {
			if len(unique) == 0 || unique[len(unique)-1].Value != item.Value {
				unique = append(unique, item)
			}
		}
		items = unique
	}
	return items
}

func canaryCommitItems(commits []remoteCommit, now time.Time) []tui.Item {
	items := make([]tui.Item, 0, len(commits))
	seen := make(map[string]bool, len(commits))
	for _, commit := range commits {
		sha := strings.ToLower(strings.TrimSpace(commit.SHA))
		if !validCommitSHA(sha) || seen[sha] {
			continue
		}
		seen[sha] = true
		published := commit.Commit.Author.Date
		if published == "" {
			published = commit.Commit.Committer.Date
		}
		items = append(items, tui.Item{
			Label:       "canary-" + sha[:7],
			Description: releasePickerDescription(remoteRelease{PublishedAt: published}, now),
			Value:       canaryCommitTarget(sha),
		})
	}
	return items
}

func canaryCommitTarget(sha string) string {
	return "canary@" + strings.ToLower(strings.TrimSpace(sha))
}

// rollingCommitSHA extracts the canonical commit identity from either a build
// stamp such as "beta@<sha>" or a resolved release such as
// "v0.1.0-beta.1@<sha>".
func rollingCommitSHA(target string) (channel, sha string, found bool) {
	prefix, sha, found := strings.Cut(strings.ToLower(strings.TrimSpace(target)), "@")
	if !found || strings.Contains(sha, "@") {
		return "", "", false
	}
	channel = prefix
	if releaseChannel := channelRelease(prefix); releaseChannel != "" {
		channel = releaseChannel
	}
	sha = strings.TrimSpace(sha)
	return channel, sha, rollingChannels[channel] && validCommitSHA(sha)
}

func canonicalRollingRelease(release remoteRelease) (string, bool) {
	if release.Draft || publishedChannelRelease(release.TagName) == "" {
		return "", false
	}
	// GitHub reports target_commitish as the branch name when the immutable tag
	// existed before its Release. The tag is the exact published identity.
	return release.TagName, true
}

func validCommitSHA(sha string) bool {
	if len(sha) != 40 {
		return false
	}
	for _, char := range sha {
		if !strings.ContainsRune("0123456789abcdef", char) {
			return false
		}
	}
	return true
}

// releaseAssetVersion returns the immutable GitHub release tag used for an
// asset lookup. Exact commit releases use the full object ID in the tag; a
// resolved SemVer channel release retains the published tag before @SHA.
func releaseAssetVersion(target string) string {
	if channel, _, ok := rollingCommitSHA(target); ok {
		normalized := strings.ToLower(strings.TrimSpace(target))
		if tag, _, tagged := strings.Cut(normalized, "@"); tagged && channelRelease(tag) == channel {
			return tag
		}
		return target
	}
	return canonicalReleaseRef(target)
}

func rollingVersionStamp(target string) string {
	if channel, sha, ok := rollingCommitSHA(target); ok {
		return channel + "@" + sha
	}
	return target
}

func releasePickerLabel(tag string) string {
	if channel, sha, canonical := rollingCommitSHA(tag); canonical {
		normalized := strings.ToLower(strings.TrimSpace(tag))
		if releaseTag, _, tagged := strings.Cut(normalized, "@"); tagged && channelRelease(releaseTag) == channel {
			tag = releaseTag
		} else {
			return channel + "-" + sha[:7]
		}
	}
	if isRollingChannel(tag) || tag == "latest" {
		return tag
	}
	if channel := channelRelease(tag); channel != "" {
		if channel == "canary" {
			_, identity, found := strings.Cut(strings.ToLower(strings.TrimSpace(tag)), "-canary.g")
			if !found || len(identity) < 7 {
				return tag
			}
			return "canary-" + strings.ToLower(identity[:7])
		}
		return tag
	}
	if strings.HasPrefix(tag, "v") {
		return tag
	}
	return "v" + tag
}

func releasePickerDescription(release remoteRelease, now time.Time) string {
	published, err := time.Parse(time.RFC3339, release.PublishedAt)
	if err != nil {
		return ""
	}
	return published.UTC().Format("01/02/2006") + "  " + relativeReleaseAge(published, now)
}

func relativeReleaseAge(published, now time.Time) string {
	elapsed := now.Sub(published)
	future := elapsed < 0
	if future {
		elapsed = -elapsed
	}
	value, unit := int(elapsed.Minutes()), "m"
	switch {
	case elapsed < time.Hour:
	case elapsed < 24*time.Hour:
		value, unit = int(elapsed.Hours()), "h"
	case elapsed < 365*24*time.Hour:
		value, unit = int(elapsed.Hours()/24), "d"
	default:
		value, unit = int(elapsed.Hours()/(365*24)), "y"
	}
	if future {
		return fmt.Sprintf("in %d%s", value, unit)
	}
	return fmt.Sprintf("%d%s ago", value, unit)
}

func releasePickerChildren(channel string, versions []tui.Item) []tui.Item {
	if len(versions) == 0 {
		return nil
	}
	items := []tui.Item{{Label: "latest", Value: channel}}
	return append(items, versions...)
}

const (
	pickerLoadMoreReleases = "\x00wago:load-more-releases"
	pickerLoadMoreCommits  = "\x00wago:load-more-commits"
)

func loadMorePickerItem(label, value string) tui.Item {
	return tui.Item{Label: label, Description: "fetch one more page", Value: value}
}

func appendLoadMorePickerItem(channel string, items []tui.Item, item tui.Item) []tui.Item {
	if len(items) == 0 {
		items = []tui.Item{{Label: "latest", Value: channel}}
	}
	return append(items, item)
}

func versionPickerItemsWithCommits(releases []remoteRelease, commits []remoteCommit, now time.Time) []tui.Item {
	return paginatedVersionPickerItems(releases, commits, now, false, false)
}

func paginatedVersionPickerItems(releases []remoteRelease, commits []remoteCommit, now time.Time, moreReleases, moreCommits bool) []tui.Item {
	canary := canaryCommitItems(commits, now)
	beta := releasePickerItems(releases, "beta", now)
	stable := releasePickerItems(releases, "", now)
	canaryChildren := releasePickerChildren("canary", canary)
	if moreCommits {
		canaryChildren = appendLoadMorePickerItem("canary", canaryChildren, loadMorePickerItem("Load older commits…", pickerLoadMoreCommits))
	}
	betaChildren := releasePickerChildren("beta", beta)
	latestChildren := releasePickerChildren("latest", stable)
	if moreReleases {
		loadMore := loadMorePickerItem("Load older releases…", pickerLoadMoreReleases)
		betaChildren = appendLoadMorePickerItem("beta", betaChildren, loadMore)
		latestChildren = appendLoadMorePickerItem("latest", latestChildren, loadMore)
	}
	channels := []tui.Item{
		channelPickerItem("Official", "latest", latestChildren),
		channelPickerItem("Beta", "beta", betaChildren),
		channelPickerItem("Canary", "canary", canaryChildren),
	}
	items := make([]tui.Item, 0, len(channels)+len(stable)+1)
	unavailable := make([]tui.Item, 0, len(channels))
	for _, channel := range channels {
		if channel.Disabled {
			unavailable = append(unavailable, channel)
		} else {
			items = append(items, channel)
		}
	}
	items = append(items, stable...)
	if moreReleases {
		items = append(items, loadMorePickerItem("Load older releases…", pickerLoadMoreReleases))
	}
	items = append(items, unavailable...)
	return items
}

func channelPickerItem(label, value string, children []tui.Item) tui.Item {
	item := tui.Item{Label: label, Value: value, Children: children}
	if len(children) == 0 {
		item.Description = "no releases available"
		item.Disabled = true
	}
	return item
}

func installPickerItemsWithCommits(releases []remoteRelease, commits []remoteCommit, now time.Time) []tui.Item {
	return addProfileChoices(versionPickerItemsWithCommits(releases, commits, now))
}

func paginatedInstallPickerItems(releases []remoteRelease, commits []remoteCommit, now time.Time, moreReleases, moreCommits bool) []tui.Item {
	return addProfileChoices(paginatedVersionPickerItems(releases, commits, now, moreReleases, moreCommits))
}

func addProfileChoices(items []tui.Item) []tui.Item {
	for i := range items {
		items[i].Children = addProfileChoices(items[i].Children)
		if items[i].Disabled || items[i].Value == "" || isPickerLoadMore(items[i].Value) {
			continue
		}
		items[i].AcceptTitle = "Choose Wago profile"
		items[i].AcceptItems = make([]tui.Item, 0, len(wagopaths.Profiles))
		for _, profile := range wagopaths.Profiles {
			builds := make([]tui.Item, 0, len(availableBuilds()))
			for _, build := range availableBuilds() {
				builds = append(builds, tui.Item{
					Label:       titleBuild(build),
					Description: build.Description(),
					Value:       installedSelectionValue(items[i].Value, profile, build),
				})
			}
			items[i].AcceptItems = append(items[i].AcceptItems, tui.Item{
				Label:       titleProfile(profile),
				Description: profile.Description(),
				AcceptTitle: "Choose Wago build",
				AcceptItems: builds,
			})
		}
	}
	return items
}

func isPickerLoadMore(value string) bool {
	return value == pickerLoadMoreReleases || value == pickerLoadMoreCommits
}

func chooseInstallPicker(releases []remoteRelease, commits []remoteCommit, now time.Time, profileValue, buildValue string, moreReleases, moreCommits bool) (string, wagopaths.Profile, wagopaths.Build, bool) {
	if profileValue != "" || buildValue != "" {
		choice, ok := tui.Choose("Install Wago version", paginatedVersionPickerItems(releases, commits, now, moreReleases, moreCommits))
		if !ok {
			return "", "", "", false
		}
		if isPickerLoadMore(choice) {
			return choice, "", "", true
		}
		profile, build, ok := chooseInstallVariant(profileValue, buildValue)
		return choice, profile, build, ok
	}
	p := tui.NewPicker("Install Wago version", paginatedInstallPickerItems(releases, commits, now, moreReleases, moreCommits))
	submitted, cancelled := tui.Run(p)
	if !submitted || cancelled {
		return "", "", "", false
	}
	if choice := p.Selected(); isPickerLoadMore(choice) {
		return choice, "", "", true
	}
	return parseInstalledSelection(p.Selected())
}

// updateVersionTarget chooses the version refreshed by `wago version update`.
// No selector means the active version; explicit channel flags make refreshing a
// rolling channel convenient without first selecting it.
func updateVersionTarget(active string, args []string, beta, canary bool) (string, error) {
	if beta && canary {
		return "", fmt.Errorf("--beta and --canary cannot be used together")
	}
	if len(args) > 1 {
		return "", fmt.Errorf("accepts at most one [version]")
	}
	if (beta || canary) && len(args) != 0 {
		return "", fmt.Errorf("a release-channel flag cannot be used with [version]")
	}
	if beta {
		return "beta", nil
	}
	if canary {
		return "canary", nil
	}
	if len(args) == 1 {
		if !isRollingChannel(args[0]) {
			return "", fmt.Errorf("%s is pinned; update only refreshes canary or beta", args[0])
		}
		return args[0], nil
	}
	if active == "" {
		return "", fmt.Errorf("no active version; use `wago version update <version>` or select --beta/--canary")
	}
	if !isRollingChannel(active) {
		return "", fmt.Errorf("active version %s is pinned; switch to canary or beta to update", active)
	}
	return active, nil
}
