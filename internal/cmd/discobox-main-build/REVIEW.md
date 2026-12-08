# discobox-main-build review

- An image `release:images` pushes that the release manifest does not pin is
  added to `unpinnedImages` in the same change. Pruning finds images by name
  (the main-build token cannot list the organization's packages), and only the
  manifest and this list name them: an image in neither keeps every main build's
  tag forever, and nothing reports it.
