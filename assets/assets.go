// Package assets holds the brand art of icebath, the very files the README shows
package assets

import _ "embed"

// The banner art: the bather in the tub, cut out on a clear background, the tub running off the right and the bottom of the picture
//
//go:embed ICE_BATH_BANNER_ART.png
var BannerArt []byte

// The wordmark for dark backgrounds: pale letters with a red stroke between ice and bath
//
//go:embed ICE_BATH_BANNER_TEXT_WHITE.png
var BannerTextWhite []byte

// The wordmark for light backgrounds: black letters with a blue stroke between ice and bath
//
//go:embed ICE_BATH_BANNER_TEXT_BLACK.png
var BannerTextBlack []byte

// The stacked mark, ice over bath, for dark backgrounds: pale letters with the red stroke between them and the red dot of the i
//
//go:embed ICE_BATH_SQUARE_LOGO.png
var SquareLogo []byte
