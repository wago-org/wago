//go:build !wago_guardpage && !(darwin && arm64 && !tinygo && !wago_target_tinygo) && !(linux && amd64 && !tinygo && !wago_target_tinygo && !wago_no_guardpage)

package regressiontest

const ExpectedBounds = "explicit"
