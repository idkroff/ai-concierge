package orgsearch

import "testing"

func resolvePhone(text string) string { return normalize(rePhone.FindString(text)) }

func TestExtractPhone(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plus7 parens", "**+7 (495) 676-99-22** — телефон ресторана «Тануки»", "74956769922"},
		{"eight 8800 spaces", "Звоните 8 800 555 35 35 круглосуточно", "78005553535"},
		{"eight parens dashes", "тел: 8(495)739-00-33, адрес ...", "74957390033"},
		{"plus7 spaces", "Контакт: +7 495 676 99 22", "74956769922"},
		{"no phone", "Адрес: Волгоградский проспект, 17", ""},
		{"ten digits no code", "495 676 99 22", ""}, // без 7/8/+7 в начале не матчим
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := resolvePhone(c.in); got != c.want {
				t.Fatalf("resolvePhone(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestIsHotline(t *testing.T) {
	if !isHotline("78007707764") {
		t.Fatal("8-800 должен считаться федеральной линией")
	}
	if isHotline("74956769922") {
		t.Fatal("городской 495 не должен считаться федеральной линией")
	}
}

func TestDescribe(t *testing.T) {
	answer := "**+7 (495) 663-86-02** — номер телефона супермаркета «ВкусВилл» по адресу: ул. Арбат, 1, Москва. [1][2]"
	got := describe(answer, "+7 (495) 663-86-02")
	want := "супермаркета «ВкусВилл» по адресу: ул. Арбат, 1, Москва."
	if got != want {
		t.Fatalf("describe = %q, want %q", got, want)
	}
}

func TestBestContentSkipsNonObjects(t *testing.T) {
	raw := []byte(`["delta", {"message":{"content":"короткий"}}, {"message":{"content":"это самый длинный финальный ответ"}}]`)
	if got := bestContent(raw); got != "это самый длинный финальный ответ" {
		t.Fatalf("bestContent = %q", got)
	}
}

func TestAddress(t *testing.T) {
	const answer = "Телефон: +7 495 000-00-00\n**Адрес:** Москва, ул. Тестовая, 1. [1]"
	if got := extractAddress(answer); got != "Москва, ул. Тестовая, 1" {
		t.Fatal(got)
	}
	if extractAddress(answer+"\nДругой номер: 8 495 000-00-01") != "" {
		t.Fatal("mixed branches")
	}
}

func TestFormattedContact(t *testing.T) {
	// Real Search API punctuation with a synthetic subscriber number.
	s := "**\\+7\u00a0495\u202f000‑00–33** — телефон ресторана. [1][3]\n\nАдрес: Тверской бульвар, 26А. [1][3]"
	got, err := parseContact(s)
	if err != nil || got.Phone != "74950000033" || got.Address != "Тверской бульвар, 26А" || got.DisplayName == "" {
		t.Fatal(got, err)
	}
	for _, invalid := range []string{s + "\nДругой филиал 8(495)000-00-34", "Код 749500000330", "Адрес неизвестен"} {
		if _, err := parseContact(invalid); err == nil {
			t.Error("unsafe destination")
		}
	}
}
