// package main Naive code generator that creates mock implementation using `testify.mock`.
package main

import (
	"bufio"
	"bytes"
	"context"
	"flag"
	"fmt"
	"go/format"
	"go/types"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"
	"text/template"

	"golang.org/x/tools/go/packages"
)

const (
	srcMockFile            = "mock_test.go"
	outputMockFile         = "mock_gen_test.go"
	outputExportedMockFile = "mock_gen.go"
)

const contextType = "context.Context"

const commentTagPattern = "// mocktail:"

// PackageDesc represent a package.
type PackageDesc struct {
	Pkg        *types.Package
	Imports    map[string]struct{}
	Interfaces []InterfaceDesc
}

// InterfaceDesc represent an interface.
type InterfaceDesc struct {
	Name       string
	Methods    []*types.Func
	TypeParams *types.TypeParamList // Generic type parameters
}

func main() {
	ctx := context.Background()

	info, err := getModuleInfo(ctx, os.Getenv("MOCKTAIL_TEST_PATH"))
	if err != nil {
		log.Fatal("get module path", err)
	}

	var exported bool
	var templateFile string
	var sourceFile string
	flag.BoolVar(&exported, "e", false, "generate exported mocks")
	flag.StringVar(&templateFile, "template", "", "path to custom template file (uses embedded template if not specified)")
	flag.StringVar(&sourceFile, "source", "", "source file containing interfaces to mock")
	flag.Parse()

	root := info.Dir

	err = os.Chdir(root)
	if err != nil {
		log.Fatalf("Chdir: %v", err)
	}

	var model map[string]PackageDesc
	if sourceFile != "" {
		model, err = processSingleFile(sourceFile, root, info.Path)
		if err != nil {
			log.Fatalf("process single file: %v", err)
		}
	} else {
		model, err = walk(root, info.Path)
		if err != nil {
			log.Fatalf("walk: %v", err)
		}
	}

	if len(model) == 0 {
		return
	}

	tmpl, err := getTemplate(templateFile)
	if err != nil {
		log.Fatalf("parse template: %v", err)
	}

	err = generate(model, exported, tmpl)
	if err != nil {
		log.Fatalf("generate: %v", err)
	}
}

// processSingleFile processes a single source file to extract interfaces for mocking.
func processSingleFile(sourceFile, root, moduleName string) (map[string]PackageDesc, error) {
	model := make(map[string]PackageDesc)

	// Convert to absolute path if relative
	if !filepath.IsAbs(sourceFile) {
		sourceFile = filepath.Join(os.Getenv("PWD"), sourceFile)
	}

	// Check if file exists
	_, err := os.Stat(sourceFile) //nolint:gosec // The path comes from the user's own -source flag.
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("source file does not exist: %s", sourceFile)
	}

	// Get the package path for this file
	fileDir := filepath.Dir(sourceFile)

	// Load the package
	pkgs, err := packages.Load(
		&packages.Config{
			Mode: packages.NeedTypes | packages.NeedSyntax | packages.NeedTypesInfo | packages.NeedFiles | packages.NeedImports | packages.NeedDeps,
			Dir:  fileDir,
		},
		".",
	)
	if err != nil {
		return nil, fmt.Errorf("load package: %w", err)
	}

	if len(pkgs) == 0 {
		return model, nil // Return empty model when no packages found
	}

	pkg := pkgs[0]
	if pkg.Types == nil {
		relDir, err := filepath.Rel(root, fileDir)
		if err != nil {
			return nil, fmt.Errorf("get relative directory: %w", err)
		}

		return nil, fmt.Errorf("package %q has no type information", path.Join(moduleName, relDir))
	}

	// Find all interfaces in the package (both exported and unexported)
	packageDesc := PackageDesc{
		Pkg:     pkg.Types,
		Imports: map[string]struct{}{},
	}

	scope := pkg.Types.Scope()
	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		if obj == nil {
			continue
		}

		// Check if it's an interface
		if named, ok := obj.Type().(*types.Named); ok {
			if interfaceType, ok := named.Underlying().(*types.Interface); ok {
				interfaceDesc := InterfaceDesc{Name: name}

				// Get all methods from the interface
				for method := range interfaceType.Methods() {
					interfaceDesc.Methods = append(interfaceDesc.Methods, method)

					// Collect imports needed for this method
					for _, imp := range getMethodImports(method, pkg.Types.Path()) {
						packageDesc.Imports[imp] = struct{}{}
					}
				}

				if len(interfaceDesc.Methods) > 0 {
					packageDesc.Interfaces = append(packageDesc.Interfaces, interfaceDesc)
				}
			}
		}
	}

	if len(packageDesc.Interfaces) > 0 {
		// Use the source file path as the key, but change the filename to match expected output location
		outputDir := filepath.Dir(sourceFile)
		outputKey := filepath.Join(outputDir, srcMockFile)
		model[outputKey] = packageDesc
	}

	return model, nil
}

//nolint:gocognit,gocyclo // The complexity is expected.
func walk(root, moduleName string) (map[string]PackageDesc, error) {
	model := make(map[string]PackageDesc)

	err := filepath.WalkDir(root, func(fp string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() {
			if d.Name() == "testdata" || d.Name() == "vendor" {
				return filepath.SkipDir
			}

			return nil
		}

		if d.Name() != srcMockFile {
			return nil
		}

		file, err := os.Open(fp)
		if err != nil {
			return err
		}

		packageDesc := PackageDesc{Imports: map[string]struct{}{}}

		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				continue
			}

			_, interfaceName, found := strings.Cut(line, commentTagPattern)
			if !found {
				continue
			}

			var importPath string
			if index := strings.LastIndex(interfaceName, "."); index > 0 {
				importPath = path.Join(moduleName, interfaceName[:index])

				interfaceName = interfaceName[index+1:]
			} else {
				filePkgName, err := filepath.Rel(root, filepath.Dir(fp))
				if err != nil {
					return err
				}

				importPath = path.Join(moduleName, filePkgName)
			}

			pkgs, err := packages.Load(
				&packages.Config{
					Mode: packages.NeedTypes,
					Dir:  root,
				},
				importPath,
			)
			if err != nil {
				return fmt.Errorf("load package %q: %w", importPath, err)
			}

			// Only one package specified by the import path has been loaded.
			lookup := pkgs[0].Types.Scope().Lookup(interfaceName)
			if lookup == nil {
				log.Printf("Unable to find: %s", interfaceName)
				continue
			}

			if packageDesc.Pkg == nil {
				packageDesc.Pkg = lookup.Pkg()
			}

			interfaceDesc := InterfaceDesc{Name: interfaceName}

			// Check if this is a generic interface
			if namedType, ok := lookup.Type().(*types.Named); ok {
				interfaceDesc.TypeParams = namedType.TypeParams()
			}

			interfaceType, ok := lookup.Type().Underlying().(*types.Interface)
			if !ok {
				return fmt.Errorf("type %q in %q is not an interface", lookup.Type(), fp)
			}

			for method := range interfaceType.Methods() {
				interfaceDesc.Methods = append(interfaceDesc.Methods, method)

				for _, imp := range getMethodImports(method, packageDesc.Pkg.Path()) {
					packageDesc.Imports[imp] = struct{}{}
				}
			}

			packageDesc.Interfaces = append(packageDesc.Interfaces, interfaceDesc)
		}

		if len(packageDesc.Interfaces) > 0 {
			model[fp] = packageDesc
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk dir: %w", err)
	}

	return model, nil
}

func getMethodImports(method *types.Func, importPath string) []string {
	signature := method.Signature()

	var imports []string

	for _, imp := range getTupleImports(signature.Params(), signature.Results()) {
		if imp != "" && imp != importPath {
			imports = append(imports, imp)
		}
	}

	return imports
}

func getTupleImports(tuples ...*types.Tuple) []string {
	var imports []string

	for _, tuple := range tuples {
		for v := range tuple.Variables() {
			imports = append(imports, getTypeImports(v.Type())...)
		}
	}

	return imports
}

func getTypeImports(t types.Type) []string {
	switch v := t.(type) {
	case *types.Basic:
		return []string{""}

	case *types.Slice:
		return getTypeImports(v.Elem())

	case *types.Array:
		return getTypeImports(v.Elem())

	case *types.Struct:
		var imports []string
		for f := range v.Fields() {
			imports = append(imports, getTypeImports(f.Type())...)
		}
		return imports

	case *types.Map:
		imports := getTypeImports(v.Key())
		imports = append(imports, getTypeImports(v.Elem())...)
		return imports

	case *types.Named:
		if v.Obj().Pkg() == nil {
			return []string{""}
		}

		return []string{v.Obj().Pkg().Path()}

	case *types.Pointer:
		return getTypeImports(v.Elem())

	case *types.Interface:
		return []string{""}

	case *types.Signature:
		return getTupleImports(v.Params(), v.Results())

	case *types.Chan:
		return []string{""}

	case *types.TypeParam:
		return []string{""}

	default:
		panic(fmt.Sprintf("OOPS %[1]T %[1]s", t))
	}
}

func generate(model map[string]PackageDesc, exported bool, tmpl *template.Template) error {
	for fp, pkgDesc := range model {
		buffer := bytes.NewBufferString("")

		// Create a Syrup instance with the first method to parse the template once
		if len(pkgDesc.Interfaces) > 0 && len(pkgDesc.Interfaces[0].Methods) > 0 {
			firstMethod := pkgDesc.Interfaces[0].Methods[0]
			templateSyrup := &Syrup{
				PkgPath:       pkgDesc.Pkg.Path(),
				InterfaceName: pkgDesc.Interfaces[0].Name,
				Method:        firstMethod,
				Signature:     firstMethod.Signature(),
				TypeParams:    pkgDesc.Interfaces[0].TypeParams,
				Template:      tmpl,
			}

			err := templateSyrup.WriteImports(buffer, pkgDesc)
			if err != nil {
				return err
			}
		}

		for _, interfaceDesc := range pkgDesc.Interfaces {
			// Write mock base using the template Syrup (or create one if we don't have one)
			// Create a Syrup for this interface
			firstMethod := interfaceDesc.Methods[0]
			baseSyrup := &Syrup{
				PkgPath:       pkgDesc.Pkg.Path(),
				InterfaceName: pkgDesc.Interfaces[0].Name,
				Method:        firstMethod,
				Signature:     firstMethod.Signature(),
				TypeParams:    pkgDesc.Interfaces[0].TypeParams,
				Template:      tmpl,
			}

			err := baseSyrup.WriteMockBase(buffer, interfaceDesc, exported)
			if err != nil {
				return err
			}

			_, _ = buffer.WriteString("\n")

			for _, method := range interfaceDesc.Methods {
				syrup := &Syrup{
					PkgPath:       pkgDesc.Pkg.Path(),
					InterfaceName: interfaceDesc.Name,
					Method:        method,
					Signature:     method.Signature(),
					TypeParams:    interfaceDesc.TypeParams,
					Template:      tmpl,
				}

				err = syrup.MockMethod(buffer)
				if err != nil {
					return err
				}

				err = syrup.Call(buffer, interfaceDesc.Methods)
				if err != nil {
					return err
				}
			}
		}

		// gofmt
		source, err := format.Source(buffer.Bytes())
		if err != nil {
			log.Println(buffer.String())
			return fmt.Errorf("source: %w", err)
		}

		fileName := outputMockFile
		if exported {
			fileName = outputExportedMockFile
		}

		out := filepath.Join(filepath.Dir(fp), fileName)

		log.Println(out)

		err = os.WriteFile(out, source, 0o640)
		if err != nil {
			return fmt.Errorf("write file: %w", err)
		}
	}

	return nil
}
