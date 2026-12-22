package crm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// CNPJInfo is what a CNPJ lookup fills in on the organization form.
type CNPJInfo struct {
	CNPJ      string `json:"cnpj"`
	Name      string `json:"name"`
	LegalName string `json:"legalName"`
	Email     string `json:"email,omitempty"`
	Phone     string `json:"phone,omitempty"`
	Segment   string `json:"segment,omitempty"`
	Address   string `json:"address,omitempty"`
	City      string `json:"city,omitempty"`
	State     string `json:"state,omitempty"`
	Active    bool   `json:"active"`
}

type CNPJLookup interface {
	Lookup(ctx context.Context, cnpj string) (CNPJInfo, error)
}

// ErrLookupUnavailable: the public registry didn't answer in time.
var ErrLookupUnavailable = errors.New("cnpj lookup unavailable")

// BrasilAPI looks CNPJs up in the free public BrasilAPI (Receita Federal data).
type BrasilAPI struct {
	Base   string
	Client *http.Client
}

func NewBrasilAPI() *BrasilAPI {
	return &BrasilAPI{Base: "https://brasilapi.com.br/api/cnpj/v1/", Client: &http.Client{Timeout: 8 * time.Second}}
}

func (b *BrasilAPI) Lookup(ctx context.Context, cnpj string) (CNPJInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.Base+cnpj, nil)
	if err != nil {
		return CNPJInfo{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "GapCore-CRM")
	res, err := b.Client.Do(req)
	if err != nil {
		return CNPJInfo{}, fmt.Errorf("%w: %v", ErrLookupUnavailable, err)
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusBadRequest:
		return CNPJInfo{}, ErrNotFound
	case res.StatusCode != http.StatusOK:
		return CNPJInfo{}, fmt.Errorf("%w: status %d", ErrLookupUnavailable, res.StatusCode)
	}
	var r struct {
		RazaoSocial     string `json:"razao_social"`
		NomeFantasia    string `json:"nome_fantasia"`
		Email           string `json:"email"`
		Telefone        string `json:"ddd_telefone_1"`
		CNAE            string `json:"cnae_fiscal_descricao"`
		Logradouro      string `json:"logradouro"`
		DescTipoLograd  string `json:"descricao_tipo_de_logradouro"`
		Numero          string `json:"numero"`
		Complemento     string `json:"complemento"`
		Bairro          string `json:"bairro"`
		CEP             string `json:"cep"`
		Municipio       string `json:"municipio"`
		UF              string `json:"uf"`
		SituacaoCadastr string `json:"descricao_situacao_cadastral"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&r); err != nil {
		return CNPJInfo{}, fmt.Errorf("%w: %v", ErrLookupUnavailable, err)
	}
	street := strings.TrimSpace(strings.Join(strings.Fields(r.DescTipoLograd+" "+r.Logradouro), " "))
	parts := []string{}
	for _, p := range []string{street, r.Numero, r.Complemento, r.Bairro} {
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, title(p))
		}
	}
	if c := cep(r.CEP); c != "" {
		parts = append(parts, c)
	}
	info := CNPJInfo{
		CNPJ:      cnpj,
		LegalName: title(r.RazaoSocial),
		Name:      title(r.NomeFantasia),
		Email:     strings.ToLower(strings.TrimSpace(r.Email)),
		Segment:   r.CNAE,
		Address:   strings.Join(parts, ", "),
		City:      title(r.Municipio),
		State:     strings.ToUpper(strings.TrimSpace(r.UF)),
		Active:    strings.EqualFold(r.SituacaoCadastr, "ATIVA"),
	}
	if info.Name == "" {
		info.Name = info.LegalName
	}
	if p, ok := NormalizePhone(r.Telefone); ok {
		info.Phone = p
	}
	return info, nil
}

func cep(s string) string {
	d := Digits(s)
	if len(d) != 8 {
		return ""
	}
	return "CEP " + d[:5] + "-" + d[5:]
}

// title turns "PADARIA SAO JOSE LTDA" into "Padaria Sao Jose Ltda".
func title(s string) string {
	words := strings.Fields(strings.ToLower(s))
	small := map[string]bool{"de": true, "da": true, "do": true, "das": true, "dos": true, "e": true}
	for i, w := range words {
		if i > 0 && small[w] {
			continue
		}
		if w == "ltda" || w == "me" || w == "epp" || w == "s/a" || w == "sa" || w == "eireli" {
			words[i] = strings.ToUpper(w)
			if w == "ltda" {
				words[i] = "Ltda"
			}
			continue
		}
		r := []rune(w)
		r[0] = []rune(strings.ToUpper(string(r[0])))[0]
		words[i] = string(r)
	}
	return strings.Join(words, " ")
}
