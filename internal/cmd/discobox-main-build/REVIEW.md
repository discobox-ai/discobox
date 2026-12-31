# Main build review

When `release:images` adds an image absent from the release manifest, add
it to [unpinnedImages](main.go) and check [pruning tests](main_test.go).
The publishing token cannot enumerate organization packages, so an image
missing from both sources silently keeps every main build tag.
