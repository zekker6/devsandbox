// Package overlay provides helpers for locating, planning, and applying
// migrations of sandbox overlay upper directories to host paths.
//
// Overlay upper layout under a sandbox's root, beside the sandbox home:
//
//	<sandboxRoot>/overlay/<safePath>/upper            — primary persistent upper
//	<sandboxRoot>/overlay/sessions/<sid>/<safePath>/upper — per-session upper
//
// where safePath is the destination mount path with the leading "/" stripped
// and remaining "/" replaced with "_".
//
// A sandbox that no launch has touched since the tree left the sandbox home
// still has it at <sandboxRoot>/home/overlay, and LocateUppers reads it there.
package overlay
