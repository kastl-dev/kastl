package main

import (
	"reflect"
	"strings"

	"github.com/desertbit/grumble"
)

// cliCommand describes what defaultArgs needs to know about a command line level: the
// flags of the command and its subcommands. The zero value is the root without command.
type cliCommand struct {
	// flags maps each flag of the command ("-o", "--older-than") to whether it takes a value.
	flags map[string]bool
	// subcommands maps the names and aliases of the subcommands.
	subcommands map[string]cliCommand
}

// describeCommands returns the command tree of app for defaultArgs.
//
// grumble does not export whether a flag takes a value, so the registered flags are read
// with reflection (read-only). If grumble's internals change, flags are treated as taking
// no value and subcommands as unknown: defaultArgs then stops moving --vm earlier, and
// grumble reports the misplaced flag instead of a command running with a wrong argument.
// TestDescribeCommands catches such a change.
func describeCommands(app *grumble.App) cliCommand {
	root := cliCommand{subcommands: map[string]cliCommand{}}
	for _, cmd := range app.Commands().All() {
		describeCommand(reflect.ValueOf(cmd).Elem(), root.subcommands)
	}
	return root
}

// describeCommand adds the grumble.Command struct value cmd under its name and aliases to into.
func describeCommand(cmd reflect.Value, into map[string]cliCommand) {
	if cmd.Kind() != reflect.Struct {
		return
	}
	desc := cliCommand{flags: map[string]bool{}, subcommands: map[string]cliCommand{}}

	for _, item := range structElems(cmd.FieldByName("flags"), "list") {
		takesValue := false
		allowEmpty := item.FieldByName("allowEmptyValue")
		if allowEmpty.Kind() == reflect.Bool {
			takesValue = !allowEmpty.Bool()
		}
		short := stringField(item, "Short")
		if short != "" {
			desc.flags["-"+short] = takesValue
		}
		long := stringField(item, "Long")
		if long != "" {
			desc.flags["--"+long] = takesValue
		}
	}
	for _, sub := range structElems(cmd.FieldByName("commands"), "list") {
		describeCommand(sub, desc.subcommands)
	}

	name := stringField(cmd, "Name")
	if name != "" {
		into[name] = desc
	}
	aliases := cmd.FieldByName("Aliases")
	if aliases.Kind() == reflect.Slice {
		for i := 0; i < aliases.Len(); i++ {
			alias := aliases.Index(i)
			if alias.Kind() == reflect.String {
				into[alias.String()] = desc
			}
		}
	}
}

// structElems returns the struct values of the slice of struct pointers in the field
// named field of the struct value v, or nil if v does not have this shape.
func structElems(v reflect.Value, field string) []reflect.Value {
	if v.Kind() != reflect.Struct {
		return nil
	}
	list := v.FieldByName(field)
	if list.Kind() != reflect.Slice {
		return nil
	}
	elems := make([]reflect.Value, 0, list.Len())
	for i := 0; i < list.Len(); i++ {
		elem := list.Index(i)
		if elem.Kind() != reflect.Pointer || elem.IsNil() || elem.Elem().Kind() != reflect.Struct {
			continue
		}
		elems = append(elems, elem.Elem())
	}
	return elems
}

// stringField returns the string field named name of the struct value v, or "".
func stringField(v reflect.Value, name string) string {
	field := v.FieldByName(name)
	if field.Kind() != reflect.String {
		return ""
	}
	return field.String()
}

// flagName returns the flag part of a command line argument, without an "=value" suffix.
func flagName(arg string) string {
	name, _, _ := strings.Cut(arg, "=")
	return name
}
