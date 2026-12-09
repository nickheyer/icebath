// Package pyast reads Python source as CPython 3.14 reads it: Tokenize is its tokenizer, Parse its ast.parse and Walk its ast.walk.
// Every position is a byte offset into the text read, and a token also carries CPython's row and column of both its ends
package pyast

import "fmt"

// Class of a syntax tree node: one constant per class of CPython's ast module, named as the class is, a lower case class capitalized
// (comprehension is Comprehension, withitem WithItem, match_case MatchCase), and the class Name called NameExpr, as the token kind Name
// holds that word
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

// Names of the classes as CPython's ast module spells them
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

// The fields of each class that hold nodes, in the order of the class's _fields. Its identifier, string, constant and integer fields
// are left out, as Node carries them in Ident, Str, Names and Int; a class holding no node field has none. CPython's type_comment
// fields stay empty, as ast.parse reads no type comment unless asked to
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

// The class's name as CPython's ast module spells it, such as Call, Name or match_case
func (k Kind) String() string {
	if k < kinds {
		return kindNames[k]
	}
	return fmt.Sprintf("Kind(%d)", uint8(k))
}

// Names of the class's fields that hold nodes, in the order of its _fields, which Node.Fields follows; shared, never to be changed
func (k Kind) Fields() []string {
	if k < kinds {
		return kindFields[k]
	}
	return nil
}

// Node of a Python syntax tree, an instance of one of CPython's ast classes
type Node struct {
	Kind Kind
	// Byte offsets [Start, End) in the source where CPython places the node (its lineno, col_offset, end_lineno and end_col_offset),
	// which leaves out the parentheses around an expression: a string starts at its prefix, and an implicitly concatenated one ends
	// with its last piece. A class CPython gives no position spans the source it was read from (Module the whole source, an operator
	// its operator token), and an expression context is empty at the start of the expression it belongs to
	Start, End int
	// The identifier the node carries: Name's id, Attribute's attr, arg's and keyword's arg, the name of FunctionDef,
	// AsyncFunctionDef, ClassDef, alias, ExceptHandler, MatchAs, MatchStar, TypeVar, ParamSpec and TypeVarTuple, ImportFrom's module and
	// MatchMapping's rest, empty where CPython has None (a ** keyword, a bare except, the wildcard _); every other class carries none
	Ident string
	// The value of a str Constant (decoded, as is each literal part of an f- or t-string) and of a bytes one (its bytes), an
	// Interpolation's expression as written, an alias's asname and a TypeIgnore's tag. A Constant of any other value, and a
	// MatchSingleton, has its value written at [Start, End): None, True, False, ... or a number
	Str string
	// The node is a Constant whose value is a str
	IsStr bool
	// The children, one entry per name of Kind.Fields() in that order: every node of a list field, the one node of a single field, and
	// no node for an optional field that is absent. A list keeps CPython's None items as nil: the key of a ** item of a Dict, the
	// default of a keyword-only parameter that has none
	Fields [][]*Node
	// The identifier lists: the names of Global and Nonlocal, and MatchClass's kwd_attrs
	Names []string
	// The integer fields: ImportFrom's level, AnnAssign's simple, comprehension's is_async, the conversion of FormattedValue and
	// Interpolation (-1 for none, else the code point of s, r or a) and TypeIgnore's lineno. On a Constant, the code point of u for a
	// str whose first piece has the u prefix (CPython's kind "u"), of b for a bytes value, else 0
	Int int
}

// The children in the node's field called name, nil when its class has no node field of that name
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

// The one node of the node's field called name: nil when the field is absent, holds no node or holds a list of more than one
func (n *Node) Child(name string) *Node {
	if nodes := n.Field(name); len(nodes) == 1 {
		return nodes[0]
	}
	return nil
}

// Walk calls yield for root and every node under it, breadth first and each node's children in the order of its fields, as CPython's
// ast.walk visits them, until yield returns false. It skips the nil items of a list and an absent root, and holds the nodes still to
// visit in a queue, so a tree of any depth is walked whole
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
