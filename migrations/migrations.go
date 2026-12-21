// Package migrations embeds the database schemas of both programs.
package migrations

import (
	"embed"
	"io/fs"
)

//go:embed orders/*.sql processor/*.sql
var files embed.FS

// Orders is the schema of the order-service database.
func Orders() fs.FS { return sub("orders") }

// Processor is the schema of the order-processor database.
func Processor() fs.FS { return sub("processor") }

func sub(dir string) fs.FS {
	fsys, err := fs.Sub(files, dir)
	if err != nil {
		panic(err) // the directory name is a compile-time constant
	}
	return fsys
}
