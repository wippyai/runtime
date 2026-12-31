// SPDX-License-Identifier: MPL-2.0

//go:build treesitter

package treesitter

/*
#include <stdint.h>
#include <stdbool.h>

typedef struct TSLanguage TSLanguage;

extern uint16_t ts_language_symbol_for_name(const TSLanguage *, const char *, uint32_t, bool);
extern uint16_t ts_language_field_id_for_name(const TSLanguage *, const char *, uint32_t);

static uint16_t wippy_ts_language_symbol_for_name(void *lang, const char *name, uint32_t length, int named) {
	if (name == NULL) {
		name = "";
	}
	return ts_language_symbol_for_name((const TSLanguage *)lang, name, length, named != 0);
}

static uint16_t wippy_ts_language_field_id_for_name(void *lang, const char *name, uint32_t length) {
	if (name == NULL) {
		name = "";
	}
	return ts_language_field_id_for_name((const TSLanguage *)lang, name, length);
}
*/
import "C"

import (
	"unsafe"

	treesitter "github.com/tree-sitter/go-tree-sitter"
)

func languageSymbolForName(lang *treesitter.Language, kind string, named bool) uint16 {
	var ptr *C.char
	if len(kind) > 0 {
		ptr = (*C.char)(unsafe.Pointer(unsafe.StringData(kind)))
	}
	cNamed := C.int(0)
	if named {
		cNamed = 1
	}
	return uint16(C.wippy_ts_language_symbol_for_name(unsafe.Pointer(lang.Inner), ptr, C.uint32_t(len(kind)), cNamed))
}

func lookupLanguageFieldID(lang *treesitter.Language, name string) uint16 {
	var ptr *C.char
	if len(name) > 0 {
		ptr = (*C.char)(unsafe.Pointer(unsafe.StringData(name)))
	}
	return uint16(C.wippy_ts_language_field_id_for_name(unsafe.Pointer(lang.Inner), ptr, C.uint32_t(len(name))))
}
