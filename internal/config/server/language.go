package server

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// spoken translates groups, sections, settings, options, and entry fields in response into language l.
func spoken(l *lang.Language, response *configv1.ListResponse) {
	if l == lang.English() {
		return
	}
	for _, group := range response.Groups {
		group.Title = l.Copy("group:"+group.Id+":title", group.Title)
	}
	for _, section := range response.Sections {
		section.Title = l.Copy("section:"+section.Key+":title", section.Title)
		section.Description = l.Copy("section:"+section.Key+":about", section.Description)
		labeled(l, section.Domain)
	}
	for _, setting := range response.Settings {
		settingSaid(l, setting, setting.EntryOf)
	}
}

// settingSaid translates a setting message using setting:<key> or setting:<table>/<field> for entry fields.
func settingSaid(l *lang.Language, setting *configv1.Setting, table string) {
	if l == lang.English() || setting == nil {
		return
	}
	id := setting.Key
	if table != "" && setting.Key != table {
		// Entry fields are keyed as <table>/<field> regardless of the specific entry name.
		_, field, _ := config.Cut(strings.TrimPrefix(setting.Key, table+"."))
		id = table + "/" + field
	}
	said(l, setting, id)
}

// said translates a setting, its options, and any nested entry fields using id as the translation key base.
func said(l *lang.Language, setting *configv1.Setting, id string) {
	name := "setting:" + id
	setting.Title = l.Copy(name+":title", setting.Title)
	setting.Description = l.Copy(name+":about", setting.Description)
	setting.Help = l.Copy(name+":help", setting.Help)
	setting.Counts = l.Copy(name+":counts", setting.Counts)
	setting.Consent = l.Copy(name+":consent", setting.Consent)
	labeled(l, setting.Domain)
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
		for _, group := range entry.Groups {
			group.Title = l.Copy(name+"/"+group.Value+":title", group.Title)
		}
	}
}

// labeled translates the label of a domain using domain:<id>:label.
func labeled(l *lang.Language, domain *configv1.Domain) {
	if domain != nil {
		domain.Label = l.Copy("domain:"+domain.Domain+":label", domain.Label)
	}
}
