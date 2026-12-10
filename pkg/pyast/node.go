// Package pyast parses Python source with CPython 3.14 semantics: Tokenize mirrors tokenize, Parse mirrors ast.parse, and Walk mirrors ast.walk.
// Positions are byte offsets into the input string; tokens also record CPython's 1-based rows and code-point columns for both endpoints.
package pyast

import "fmt"

// Kind identifies an AST node class, with one constant per concrete class in CPython's ast module.
// Lowercase class names are capitalized (Comprehension, WithItem, MatchCase), and Name becomes NameExpr to avoid conflicting with the Name token kind.
type Kind uint8

const (
	// Modules
	Module Kind = iota
	Interactive
	Expression
	FunctionType
	// Statements
	FunctionDef
	AsyncFunctionDef
	ClassDef
	Return
	Delete
	Assign
	TypeAlias
	AugAssign
	AnnAssign
	For
	AsyncFor
	While
	If
	With
	AsyncWith
	Match
	Raise
	Try
	TryStar
	Assert
	Import
	ImportFrom
	Global
	Nonlocal
	Expr
	Pass
	Break
	Continue
	// Expressions
	BoolOp
	NamedExpr
	BinOp
	UnaryOp
	Lambda
	IfExp
	Dict
	Set
	ListComp
	SetComp
	DictComp
	GeneratorExp
	Await
	Yield
	YieldFrom
	Compare
	Call
	FormattedValue
	Interpolation
	JoinedStr
	TemplateStr
	Constant
	Attribute
	Subscript
	Starred
	NameExpr
	List
	Tuple
	Slice
	// Expression contexts
	Load
	Store
	Del
	// Boolean operators
	And
	Or
	// Binary operators
	Add
	Sub
	Mult
	MatMult
	Div
	Mod
	Pow
	LShift
	RShift
	BitOr
	BitXor
	BitAnd
	FloorDiv
	// Unary operators
	Invert
	Not
	UAdd
	USub
	// Comparison operators
	Eq
	NotEq
	Lt
	LtE
	Gt
	GtE
	Is
	IsNot
	In
	NotIn
	// The parts of statements and expressions
	Comprehension
	ExceptHandler
	Arguments
	Arg
	Keyword
	Alias
	WithItem
	MatchCase
	// Patterns
	MatchValue
	MatchSingleton
	MatchSequence
	MatchMapping
	MatchClass
	MatchStar
	MatchAs
	MatchOr
	// Type comments and type parameters
	TypeIgnore
	TypeVar
	ParamSpec
	TypeVarTuple
	kinds // number of classes
)

// kindNames maps each Kind to its CPython ast class name.
var kindNames = [kinds]string{
	Module: "Module", Interactive: "Interactive", Expression: "Expression", FunctionType: "FunctionType",
	FunctionDef: "FunctionDef", AsyncFunctionDef: "AsyncFunctionDef", ClassDef: "ClassDef", Return: "Return", Delete: "Delete",
	Assign: "Assign", TypeAlias: "TypeAlias", AugAssign: "AugAssign", AnnAssign: "AnnAssign", For: "For", AsyncFor: "AsyncFor",
	While: "While", If: "If", With: "With", AsyncWith: "AsyncWith", Match: "Match", Raise: "Raise", Try: "Try", TryStar: "TryStar",
	Assert: "Assert", Import: "Import", ImportFrom: "ImportFrom", Global: "Global", Nonlocal: "Nonlocal", Expr: "Expr", Pass: "Pass",
	Break: "Break", Continue: "Continue",
	BoolOp: "BoolOp", NamedExpr: "NamedExpr", BinOp: "BinOp", UnaryOp: "UnaryOp", Lambda: "Lambda", IfExp: "IfExp", Dict: "Dict",
	Set: "Set", ListComp: "ListComp", SetComp: "SetComp", DictComp: "DictComp", GeneratorExp: "GeneratorExp", Await: "Await",
	Yield: "Yield", YieldFrom: "YieldFrom", Compare: "Compare", Call: "Call", FormattedValue: "FormattedValue",
	Interpolation: "Interpolation", JoinedStr: "JoinedStr", TemplateStr: "TemplateStr", Constant: "Constant", Attribute: "Attribute",
	Subscript: "Subscript", Starred: "Starred", NameExpr: "Name", List: "List", Tuple: "Tuple", Slice: "Slice",
	Load: "Load", Store: "Store", Del: "Del",
	And: "And", Or: "Or",
	Add: "Add", Sub: "Sub", Mult: "Mult", MatMult: "MatMult", Div: "Div", Mod: "Mod", Pow: "Pow", LShift: "LShift", RShift: "RShift",
	BitOr: "BitOr", BitXor: "BitXor", BitAnd: "BitAnd", FloorDiv: "FloorDiv",
	Invert: "Invert", Not: "Not", UAdd: "UAdd", USub: "USub",
	Eq: "Eq", NotEq: "NotEq", Lt: "Lt", LtE: "LtE", Gt: "Gt", GtE: "GtE", Is: "Is", IsNot: "IsNot", In: "In", NotIn: "NotIn",
	Comprehension: "comprehension", ExceptHandler: "ExceptHandler", Arguments: "arguments", Arg: "arg", Keyword: "keyword",
	Alias: "alias", WithItem: "withitem", MatchCase: "match_case",
	MatchValue: "MatchValue", MatchSingleton: "MatchSingleton", MatchSequence: "MatchSequence", MatchMapping: "MatchMapping",
	MatchClass: "MatchClass", MatchStar: "MatchStar", MatchAs: "MatchAs", MatchOr: "MatchOr",
	TypeIgnore: "TypeIgnore", TypeVar: "TypeVar", ParamSpec: "ParamSpec", TypeVarTuple: "TypeVarTuple",
}

// kindFields lists the node-valued fields for each Kind in CPython's _fields order.
// Scalar fields live on Node directly (Ident, Str, Names, Int), and type_comment fields remain empty because ast.parse omits them by default.
var kindFields = [kinds][]string{
	Module:           {"body", "type_ignores"},
	Interactive:      {"body"},
	Expression:       {"body"},
	FunctionType:     {"argtypes", "returns"},
	FunctionDef:      {"args", "body", "decorator_list", "returns", "type_params"},
	AsyncFunctionDef: {"args", "body", "decorator_list", "returns", "type_params"},
	ClassDef:         {"bases", "keywords", "body", "decorator_list", "type_params"},
	Return:           {"value"},
	Delete:           {"targets"},
	Assign:           {"targets", "value"},
	TypeAlias:        {"name", "type_params", "value"},
	AugAssign:        {"target", "op", "value"},
	AnnAssign:        {"target", "annotation", "value"},
	For:              {"target", "iter", "body", "orelse"},
	AsyncFor:         {"target", "iter", "body", "orelse"},
	While:            {"test", "body", "orelse"},
	If:               {"test", "body", "orelse"},
	With:             {"items", "body"},
	AsyncWith:        {"items", "body"},
	Match:            {"subject", "cases"},
	Raise:            {"exc", "cause"},
	Try:              {"body", "handlers", "orelse", "finalbody"},
	TryStar:          {"body", "handlers", "orelse", "finalbody"},
	Assert:           {"test", "msg"},
	Import:           {"names"},
	ImportFrom:       {"names"},
	Expr:             {"value"},
	BoolOp:           {"op", "values"},
	NamedExpr:        {"target", "value"},
	BinOp:            {"left", "op", "right"},
	UnaryOp:          {"op", "operand"},
	Lambda:           {"args", "body"},
	IfExp:            {"test", "body", "orelse"},
	Dict:             {"keys", "values"},
	Set:              {"elts"},
	ListComp:         {"elt", "generators"},
	SetComp:          {"elt", "generators"},
	DictComp:         {"key", "value", "generators"},
	GeneratorExp:     {"elt", "generators"},
	Await:            {"value"},
	Yield:            {"value"},
	YieldFrom:        {"value"},
	Compare:          {"left", "ops", "comparators"},
	Call:             {"func", "args", "keywords"},
	FormattedValue:   {"value", "format_spec"},
	Interpolation:    {"value", "format_spec"},
	JoinedStr:        {"values"},
	TemplateStr:      {"values"},
	Attribute:        {"value", "ctx"},
	Subscript:        {"value", "slice", "ctx"},
	Starred:          {"value", "ctx"},
	NameExpr:         {"ctx"},
	List:             {"elts", "ctx"},
	Tuple:            {"elts", "ctx"},
	Slice:            {"lower", "upper", "step"},
	Comprehension:    {"target", "iter", "ifs"},
	ExceptHandler:    {"type", "body"},
	Arguments:        {"posonlyargs", "args", "vararg", "kwonlyargs", "kw_defaults", "kwarg", "defaults"},
	Arg:              {"annotation"},
	Keyword:          {"value"},
	WithItem:         {"context_expr", "optional_vars"},
	MatchCase:        {"pattern", "guard", "body"},
	MatchValue:       {"value"},
	MatchSequence:    {"patterns"},
	MatchMapping:     {"keys", "patterns"},
	MatchClass:       {"cls", "patterns", "kwd_patterns"},
	MatchAs:          {"pattern"},
	MatchOr:          {"patterns"},
	TypeVar:          {"bound", "default_value"},
	ParamSpec:        {"default_value"},
	TypeVarTuple:     {"default_value"},
}

// String returns the CPython ast class name for k (such as "Call", "Name", or "match_case").
func (k Kind) String() string {
	if k < kinds {
		return kindNames[k]
	}
	return fmt.Sprintf("Kind(%d)", uint8(k))
}

// Fields returns the node-valued field names for k in CPython's _fields order. The returned slice is shared and must not be modified.
func (k Kind) Fields() []string {
	if k < kinds {
		return kindFields[k]
	}
	return nil
}

// Node represents a Python AST node corresponding to one of CPython's ast classes.
type Node struct {
	Kind Kind
	// Start and End are byte offsets [Start, End) matching CPython's position span (excluding surrounding parentheses).
	// Unpositioned classes span their parsed source (Module spans the input; operators span their token), and expression contexts are zero-length at the expression start.
	Start, End int
	// Ident stores the node's single identifier (such as Name.id, Attribute.attr, definition names, or ImportFrom.module), or "" when CPython uses None or the class has no identifier.
	Ident string
	// Str stores the decoded value of a str or bytes Constant (including f-string and t-string literal parts), an Interpolation's raw expression text, an alias asname, or a TypeIgnore tag.
	// Other Constant values and MatchSingleton nodes use the source slice [Start, End) directly.
	Str string
	// IsStr reports whether this Constant represents a str value.
	IsStr bool
	// Fields stores child node slices aligned with Kind.Fields(): single fields contain zero or one element, and list fields retain nil entries for CPython None items (such as ** Dict keys or missing kw_defaults).
	Fields [][]*Node
	// Names stores identifier lists for Global, Nonlocal, and MatchClass.kwd_attrs.
	Names []string
	// Int stores integer fields (ImportFrom.level, AnnAssign.simple, comprehension.is_async, TypeIgnore.lineno, or conversion character code / -1 for FormattedValue and Interpolation).
	// On Constant nodes, Int is 'u' for u-prefixed strings, 'b' for bytes, or 0 otherwise.
	Int int
}

// Field returns the child slice for the named field, or nil if absent.
func (n *Node) Field(name string) []*Node {
	for i, field := range n.Kind.Fields() {
		if field == name {
			if i < len(n.Fields) {
				return n.Fields[i]
			}
			return nil
		}
	}
	return nil
}

// Child returns the single child node for the named field, or nil if the field is absent, empty, or contains multiple nodes.
func (n *Node) Child(name string) *Node {
	if nodes := n.Field(name); len(nodes) == 1 {
		return nodes[0]
	}
	return nil
}

// Walk visits root and its descendants in breadth-first field order (matching CPython's ast.walk) until yield returns false.
// It ignores a nil root or nil list elements and uses an explicit queue to support arbitrary tree depths.
func Walk(root *Node, yield func(*Node) bool) {
	if root == nil {
		return
	}
	queue := []*Node{root}
	for i := 0; i < len(queue); i++ {
		n := queue[i]
		for _, field := range n.Fields {
			for _, child := range field {
				if child != nil {
					queue = append(queue, child)
				}
			}
		}
		if !yield(n) {
			return
		}
	}
}
