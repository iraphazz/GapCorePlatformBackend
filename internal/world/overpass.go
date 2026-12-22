package world

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrBusy: no Overpass server answered.
var ErrBusy = errors.New("overpass busy")

// Limit caps the businesses of one city.
const Limit = 2500

const maxResponse = 32 << 20

// Endpoints are public Overpass servers. They are shared and often slow or
// down, so all of them are asked at once and the first good answer wins.
var Endpoints = []string{
	"https://overpass-api.de/api/interpreter",
	"https://maps.mail.ru/osm/tools/overpass/api/interpreter",
	"https://overpass.private.coffee/api/interpreter",
}

// Overpass fetches the raw OSM elements of a city.
type Overpass struct {
	Endpoints []string
	Client    *http.Client
	Timeout   time.Duration
}

func NewOverpass() *Overpass {
	return &Overpass{Endpoints: Endpoints, Client: &http.Client{}, Timeout: 75 * time.Second}
}

// Municipality boundaries in OSM carry the IBGE code.
func query(ibge int) string {
	return fmt.Sprintf(`[out:json][timeout:70];
area["IBGE:GEOCODIGO"="%d"]["boundary"="administrative"]->.city;
(
  nwr["shop"]["name"](area.city);
  nwr["amenity"~"^(restaurant|cafe|fast_food|bar|pub|ice_cream|food_court|pharmacy|clinic|dentist|doctors|veterinary|fuel|car_wash|car_rental|bank|marketplace|coworking_space|driving_school|language_school)$"]["name"](area.city);
  nwr["office"~"^(company|estate_agent|lawyer|accountant|insurance|it|architect|advertising_agency|consulting)$"]["name"](area.city);
  nwr["craft"]["name"](area.city);
  nwr["tourism"~"^(hotel|motel|hostel|guest_house)$"]["name"](area.city);
  nwr["leisure"~"^(fitness_centre|sports_centre|dance)$"]["name"](area.city);
);
out center tags %d;`, ibge, Limit)
}

// Fetch asks every server at once. An empty answer only counts when nobody has
// anything better: a mirror with old area data answers "nothing" very fast.
func (o *Overpass) Fetch(ctx context.Context, ibge int) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()

	type answer struct {
		elements json.RawMessage
		err      error
	}
	answers := make(chan answer, len(o.Endpoints))
	q := query(ibge)
	for _, endpoint := range o.Endpoints {
		go func() {
			elements, err := o.ask(ctx, endpoint, q)
			answers <- answer{elements, err}
		}()
	}

	var empty json.RawMessage
	var failures []error
	for range o.Endpoints {
		a := <-answers
		switch {
		case a.err != nil:
			failures = append(failures, a.err)
		case isEmpty(a.elements):
			empty = a.elements
		default:
			return a.elements, nil
		}
	}
	if empty != nil {
		return empty, nil
	}
	return nil, fmt.Errorf("%w: %w", ErrBusy, errors.Join(failures...))
}

func (o *Overpass) ask(ctx context.Context, endpoint, q string) (json.RawMessage, error) {
	body := url.Values{"data": {q}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// Without a User-Agent of its own, overpass-api.de answers 406.
	req.Header.Set("User-Agent", "GapCorePlatform/1.0")
	res, err := o.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: status %d", endpoint, res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponse))
	if err != nil {
		return nil, err
	}
	var out struct {
		Elements json.RawMessage `json:"elements"`
		Remark   string          `json:"remark"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("%s: %w", endpoint, err)
	}
	// A remark means the server gave up midway: the list is incomplete.
	if out.Remark != "" || len(out.Elements) == 0 {
		return nil, fmt.Errorf("%s: incomplete answer: %s", endpoint, out.Remark)
	}
	return out.Elements, nil
}

// isEmpty: Overpass pretty-prints, so an empty list isn't always "[]".
func isEmpty(elements json.RawMessage) bool {
	var list []json.RawMessage
	return json.Unmarshal(elements, &list) == nil && len(list) == 0
}
