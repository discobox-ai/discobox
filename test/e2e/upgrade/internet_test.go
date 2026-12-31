package upgrade

import "fmt"

var internetCheck = check{
	setupName:  "A command in the box can download a file over HTTPS",
	verifyName: "A command in the box can still download a file over HTTPS",
	about:      "box",
	needsBox:   true,
	setup:      downloadInBox,
	verify:     downloadInBox,
}

// downloadInBox downloads a file whose content the test knows, so that an error
// page that some proxy answers with does not pass for it.
func downloadInBox(b *box) error {
	url, want := suite.from.manifestURL, suite.from.manifestText
	got, err := b.exec("", `curl -sSfL --max-time 60 "$1"`, url)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("%s in the box = %q, want %q", url, got, want)
	}
	return nil
}
