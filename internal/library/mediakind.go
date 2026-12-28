package library

import (
	"path/filepath"
	"regexp"
	"strings"
)

// mediakind.go tells what kind of file a path is, from its name alone.

// Library entry types.
const (
	docTypeMovie    = "movie"
	docTypeShow     = "show"
	docTypeSubtitle = "subtitle"
	docTypeAudio    = "audio"
)

// Kinds of video that are not simply a film or an episode.
const (
	SubTypeNormal = "NORMAL"
	SubTypeDCIM   = "DCIM" // from a camera or a phone
	SubTypeVOB    = "VOB"  // a chapter of a copied DVD
	SubTypeSample = "SAMPLE"
	SubTypeWarez  = "WAREZGRP" // a release group's advert
	SubTypeAdult  = "ADULT"
)

func set(words string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(words) {
		m[w] = true
	}
	return m
}

// The container and stream extensions ffmpeg plays that turn up in a video folder. An extension
// both sound and video use (.ogv) counts as sound here, as it always has.
var (
	audioExt = set("a52 aac aif aiff alac ape au dts flac m1s m2a m4a mp2 mp3 mpa oga ogg ogv opus ra spx wav wma")
	videoExt = set("261 264 265 3g2 3gp avi bik divx dv dvr-ms flv gifv h261 h263 h264 h265 ivf m1v m2s m2t m2ts m2v m4v mj2 mk3d mka mks mkv mov mp2v mp4 mp4v mpe mpeg mpg mpg2 mpg4 mpgv mpv2 mts nsv ogm ogv qt rm rmvb rv ts tts vob vp3 vp6 vp7 vp8 webm wmv wtv xvid yuv")
	subExt   = set("ass sami smi srt ssa sub vtt webvtt")
)

// DetermineType returns AUDIO, VIDEO or SUBTITLE for a path, or "" for anything else. Extensions
// are compared as written: MOVIE.MKV is not recognised.
func DetermineType(path string) string {
	ext := strings.TrimPrefix(filepath.Ext(path), ".")
	switch {
	case audioExt[ext]:
		return "AUDIO"
	case videoExt[ext]:
		return "VIDEO"
	case subExt[ext]:
		return "SUBTITLE"
	}
	return ""
}

var (
	dvdChapter  = regexp.MustCompile(`(?i)^VTS_(\d{1,2})_(\d{1,2})$`)
	cameraName  = regexp.MustCompile(`(?i)^[a-z]{3,4}_?\d[\d_]+(?:\.|$)|^[a-z]{3,4}_20\d{6}_\d{6}|^\d{3}[\d_-]{2,}$`)
	cameraStamp = regexp.MustCompile(`^20\d\d(?:[ ._-]\d{1,2}){5}$`)
	sampleName  = regexp.MustCompile(`(?i)sample\d?$|^sample[ ._-]`)
	adultPlace  = regexp.MustCompile(`(?i)[\\/](?:xxx|adult|porn|(?:movies )?for adults)[\\/]`)
	adultWord   = regexp.MustCompile(`(?i)porn|xvideos|xhamster|redtube|youjizz|brazzers`)
)

// GetVideoSubType tells camera clips, DVD chapters, samples, adverts and adult videos apart from
// everything else.
func GetVideoSubType(path string) string {
	base := filepath.Base(path)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	switch {
	case dvdChapter.MatchString(stem):
		return SubTypeVOB
	case cameraName.MatchString(stem), cameraStamp.MatchString(stem):
		return SubTypeDCIM
	case sampleName.MatchString(stem):
		return SubTypeSample
	case strings.EqualFold(stem, "rarbg.com"), strings.EqualFold(stem, "etrg"):
		return SubTypeWarez
	case adultPlace.MatchString(path), adultWord.MatchString(base):
		return SubTypeAdult
	}
	return SubTypeNormal
}
