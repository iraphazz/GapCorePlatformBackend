package crm

import (
	"errors"
	"testing"
)

func TestValidCNPJ(t *testing.T) {
	for cnpj, want := range map[string]bool{
		"11222333000181": true,  // classic valid example
		"11222333000182": false, // wrong check digit
		"00000000000000": false, // repeated digits
		"1122233300018":  false, // too short
	} {
		if got := ValidCNPJ(cnpj); got != want {
			t.Errorf("ValidCNPJ(%s) = %v, want %v", cnpj, got, want)
		}
	}
}

func TestNormalizePhone(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"(11) 98888-7777", "11988887777", true},
		{"+55 11 98888-7777", "5511988887777", true},
		{"011 3333-4444", "1133334444", true},
		{"", "", true},
		{"123", "123", false},
	}
	for _, c := range cases {
		got, ok := NormalizePhone(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("NormalizePhone(%q) = %q,%v want %q,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestSearchTerm(t *testing.T) {
	for in, want := range map[string]string{
		"José":         "José", // accents are handled by crm_norm in SQL
		"(11) 9888":    "119888",
		"100% natural": `100\% natural`,
		"a_b":          `a\_b`,
	} {
		if got := searchTerm(in); got != want {
			t.Errorf("searchTerm(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormalizeOrganization(t *testing.T) {
	s := func(v string) *string { return &v }
	f := OrganizationFields{Name: s("  Padaria   do Zé "), CNPJ: s("11.222.333/0001-81"), State: s("sp"), Phone: s("(11) 3333-4444")}
	if err := normalizeOrganization(&f, true); err != nil {
		t.Fatal(err)
	}
	if *f.Name != "Padaria do Zé" || *f.CNPJ != "11222333000181" || *f.State != "SP" || *f.Phone != "1133334444" {
		t.Fatalf("unexpected normalization: %q %q %q %q", *f.Name, *f.CNPJ, *f.State, *f.Phone)
	}
	bad := OrganizationFields{Name: s("X"), CNPJ: s("11.222.333/0001-82")}
	var fe *FieldError
	if err := normalizeOrganization(&bad, true); !errors.As(err, &fe) || fe.Field != "cnpj" {
		t.Fatalf("want cnpj field error, got %v", err)
	}
	if err := normalizeOrganization(&OrganizationFields{}, true); !errors.As(err, &fe) || fe.Field != "name" {
		t.Fatalf("want name required, got %v", err)
	}
}

func TestNormalizeContact(t *testing.T) {
	s := func(v string) *string { return &v }
	var fe *FieldError
	if err := normalizeContact(&ContactFields{Name: s("Ana"), Email: s("ana@")}, true); !errors.As(err, &fe) || fe.Field != "email" {
		t.Fatalf("want email error, got %v", err)
	}
	f := ContactFields{Name: s("Ana"), Email: s(" Ana@Padaria.com.br ")}
	if err := normalizeContact(&f, true); err != nil || *f.Email != "ana@padaria.com.br" {
		t.Fatalf("email not normalized: %v %q", err, *f.Email)
	}
	// Editing without a name keeps the name.
	if err := normalizeContact(&ContactFields{JobTitle: s("Dona")}, false); err != nil {
		t.Fatal(err)
	}
}

func TestTitleAndBRL(t *testing.T) {
	if got := title("PADARIA SAO JOSE DA SILVA LTDA"); got != "Padaria Sao Jose da Silva Ltda" {
		t.Errorf("title = %q", got)
	}
	if got := brl(123456789); got != "R$ 1.234.567" {
		t.Errorf("brl = %q", got)
	}
}
