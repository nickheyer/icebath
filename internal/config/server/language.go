package server

import (
	"strings"

	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// The listing in the language of the request: every group, section, setting and option said by its structural name, else by its English
func spoken(l *lang.Language, response *configv1.ListResponse) {
	if l == lang.English {
		return
	}
	for _, group := range response.Groups {
		group.Title = l.Copy("group:"+group.Id+":title", group.Title)
	}
	for _, section := range response.Sections {
		section.Title = l.Copy("section:"+section.Key+":title", section.Title)
		section.Description = l.Copy("section:"+section.Key+":about", section.Description)
	}
	for _, setting := range response.Settings {
		settingSaid(l, setting, setting.EntryOf)
	}
}

// The words of a setting in the language: setting:<key> for one of its own, setting:<table>/<field> for a declared field of the entries
// of a table, the same name whether the table declares it or it is listed below one entry of the table, so one field has one name
func settingSaid(l *lang.Language, setting *configv1.Setting, table string) {
	if l == lang.English || setting == nil {
		return
	}
	id := setting.Key
	if table != "" && setting.Key != table {
		// A field listed below one entry is keyed by the table, the name of the entry and the field's key as declared
		_, field, _ := strings.Cut(strings.TrimPrefix(setting.Key, table+"."), ".")
		id = table + "/" + field
	}
	said(l, setting, id)
}

// Says the words of the setting named by its structural id, each of its options (option:<id>=<value>) and each field of its entries
// (<id>/<field>). Words said already are left as they are, so an entry several fields share is said once whatever the number of times
// it is reached
func said(l *lang.Language, setting *configv1.Setting, id string) {
	name := "setting:" + id
	setting.Title = l.Copy(name+":title", setting.Title)
	setting.Description = l.Copy(name+":about", setting.Description)
	setting.Help = l.Copy(name+":help", setting.Help)
	setting.Zero = l.Copy(name+":zero", setting.Zero)
	setting.Counts = l.Copy(name+":counts", setting.Counts)
	setting.Unset = l.Copy(name+":null", setting.Unset)
	setting.Consent = l.Copy(name+":consent", setting.Consent)
	for _, option := range setting.Options {
		at := "option:" + id + "=" + option.Value
		option.Title = l.Copy(at+":title", option.Title)
		option.Description = l.Copy(at+":about", option.Description)
	}
	if entry := setting.Entry; entry != nil {
		entry.Noun = l.Copy(name+":noun", entry.Noun)
		entry.Name = l.Copy(name+":name", entry.Name)
		for _, field := range entry.Fields {
			said(l, field, id+"/"+field.Key)
		}
	}
}
