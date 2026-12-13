package entity

// ParsedCall — результат /parse: готовый телефон, цель звонка и (опц.) найденная организация.
type ParsedCall struct {
	PhoneNumber  string
	Address      string
	Organization string
	Context      string
	DisplayName  string
	IsHotline    bool
}
