// The app's two typefaces, served from the app itself.
//
// IBM Plex Sans and IBM Plex Mono (SIL Open Font License 1.1) come from
// the @fontsource packages; Vite copies the font files into the bundle
// and rewrites the @font-face URLs to them. Nothing is fetched from a
// font service: an operator's browser talks to this install and no one
// else, and the app looks the same on a network with no internet.
//
// The weights are the ones index.css and the components use. Add a
// weight here before using it, or the browser fakes it.
import '@fontsource/ibm-plex-sans/400.css'
import '@fontsource/ibm-plex-sans/500.css'
import '@fontsource/ibm-plex-sans/600.css'
import '@fontsource/ibm-plex-sans/700.css'
import '@fontsource/ibm-plex-mono/400.css'
import '@fontsource/ibm-plex-mono/500.css'
import '@fontsource/ibm-plex-mono/600.css'
