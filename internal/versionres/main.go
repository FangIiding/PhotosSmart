package main

import (
	"encoding/json"
	"github.com/tc-hib/winres"
	"github.com/tc-hib/winres/version"
	"os"
)

func check(e error) {
	if e != nil {
		panic(e)
	}
}
func main() {
	raw, e := os.ReadFile("build/windows/info.json")
	check(e)
	var info version.Info
	check(json.Unmarshal(raw, &info))
	var rs winres.ResourceSet
	rs.SetVersionInfo(info)
	f, e := os.Create("version_windows_amd64.syso")
	check(e)
	check(rs.WriteObject(f, winres.ArchAMD64))
	check(f.Close())
}
