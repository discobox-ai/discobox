package harnessbundle

import (
	"strings"
	"testing"
)

// Compiling erases types, keeps every value import, and points each relative
// TypeScript specifier at the module compiled beside it, wherever esbuild
// writes one; a string that only looks like a path is data and is kept.
func TestCompileRewritesOnlyRelativeImportSpecifiers(t *testing.T) {
	source := `import fs from 'node:fs'
import type { T } from './types.ts'
import { a } from './a.ts'
import './side.mts'
export { b } from '../b.ts'
export * from './c.mts'
const data: T = { path: './data.ts', other: "../other.mts" }
export async function load(): Promise<unknown> {
  return import('./lazy.ts')
}
export const x = [fs, a, data]
`
	out, err := Compile("test/x.ts", []byte(source))
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	for _, want := range []string{`from "node:fs"`, `from "./a.mjs"`, `import "./side.mjs"`, `from "../b.mjs"`, `from "./c.mjs"`, `import("./lazy.mjs")`, `"./data.ts"`, `"../other.mts"`} {
		if !strings.Contains(got, want) {
			t.Errorf("compiled module lacks %s:\n%s", want, got)
		}
	}
	if strings.Contains(got, "types") {
		t.Errorf("a type-only import survived:\n%s", got)
	}
	if again, _ := Compile("test/x.ts", []byte(source)); string(again) != got {
		t.Error("the same source compiled to different bytes")
	}
}

// A source that does not parse is refused, naming the file.
func TestCompileRefusesWhatDoesNotParse(t *testing.T) {
	if _, err := Compile("test/broken.ts", []byte("export const = ;")); err == nil || !strings.Contains(err.Error(), "test/broken.ts") {
		t.Fatalf("err = %v", err)
	}
}
