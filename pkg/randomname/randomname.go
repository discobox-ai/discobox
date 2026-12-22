// Package randomname generates the handle a new box gets when none is given:
// an ordinary person's first and last name, such as "bob_smith".
package randomname

import (
	"crypto/rand"
	"fmt"
	"io"
	"slices"
)

// firstNames and surnames are common names from many cultures, spelled in
// lowercase ASCII with accents dropped, so a handle needs no quoting in a
// shell and no escaping in a URL. Each list stays under 256 entries, since
// randomItem reads one byte per draw.
var firstNames = [...]string{
	"alice", "amy", "anna", "ben", "bob", "brian", "chris", "claire",
	"david", "daniel", "ellen", "emily", "emma", "george", "grace", "hannah",
	"henry", "jack", "james", "jason", "jessica", "john", "kate", "kevin",
	"laura", "linda", "lucy", "mark", "mary", "megan", "michael", "nora",
	"olivia", "paul", "peter", "rachel", "sam", "sarah", "tom", "will",
	"jose", "maria", "carlos", "lucia", "diego", "sofia", "javier", "carmen",
	"miguel", "elena", "luis", "isabel", "pablo", "rosa", "andres", "valeria",
	"mateo", "camila", "ricardo", "paula", "pedro", "ana", "juan", "gabriela",
	"sergio", "adriana", "ramon", "marisol", "joao", "beatriz", "tiago", "ines",
	"rafael", "larissa", "pierre", "camille", "louis", "chloe", "julien", "margot",
	"jonas", "lena", "felix", "greta", "lukas", "frieda", "marco", "giulia",
	"luca", "chiara", "francesca", "lars", "ingrid", "erik", "astrid", "nils",
	"freya", "sven", "femke", "aino", "mikko", "ivan", "olga", "dmitri",
	"katya", "pavel", "milena", "tomasz", "agnieszka", "andrei", "ioana", "bence",
	"zsofia", "nikos", "eleni", "emre", "elif", "mehmet", "zeynep", "omar",
	"fatima", "ahmed", "layla", "karim", "noor", "yusuf", "amira", "hassan",
	"salma", "reza", "shirin", "dariush", "parisa", "noam", "tamar", "avi",
	"yael", "arjun", "priya", "rahul", "ananya", "vikram", "kavya", "rohan",
	"deepa", "sanjay", "meera", "amit", "neha", "ravi", "pooja", "wei",
	"mei", "jun", "ling", "hao", "xin", "yong", "lan", "jie",
	"yan", "hiroshi", "yuki", "kenji", "aiko", "takeshi", "sakura", "haruto",
	"emi", "minjun", "jiwoo", "seojun", "hana", "jisoo", "dohyun", "minh",
	"linh", "tuan", "thao", "somchai", "ploy", "budi", "putri", "agus",
	"dewi", "liza", "kwame", "ama", "chidi", "ngozi", "tunde", "amara",
	"kofi", "zola", "juma", "wanjiru", "thabo", "lerato", "femi", "adaeze",
	"sipho", "nia", "abebe", "makeda", "moussa", "aminata", "kai", "moana",
	"aroha", "tane", "liam", "siobhan", "sean", "aoife", "ewan", "isla",
}

var surnames = [...]string{
	"smith", "johnson", "brown", "taylor", "miller", "davis", "clark", "lewis",
	"walker", "hall", "young", "king", "scott", "green", "baker", "adams",
	"nelson", "hill", "campbell", "mitchell", "roberts", "carter", "phillips", "evans",
	"turner", "parker", "collins", "edwards", "stewart", "morris", "murphy", "cook",
	"rogers", "morgan", "cooper", "peterson", "bailey", "reed", "kelly", "howard",
	"ward", "brooks", "gray", "hughes", "price", "bennett", "wood", "barnes",
	"ross", "fisher", "hayes", "myers", "ford", "graham", "sullivan", "wallace",
	"cole", "reynolds", "palmer", "hunt", "murray", "foster", "ramirez", "garcia",
	"rodriguez", "martinez", "hernandez", "lopez", "gonzalez", "perez", "sanchez", "torres",
	"flores", "rivera", "gomez", "diaz", "morales", "ortiz", "castillo", "romero",
	"herrera", "medina", "vargas", "castro", "ruiz", "alvarez", "mendoza", "guzman",
	"salazar", "delgado", "navarro", "vega", "silva", "santos", "oliveira", "souza",
	"costa", "pereira", "almeida", "ferreira", "carvalho", "ribeiro", "martin", "bernard",
	"dubois", "moreau", "laurent", "lefebvre", "girard", "fontaine", "muller", "schmidt",
	"schneider", "fischer", "weber", "becker", "wagner", "hoffmann", "richter", "rossi",
	"russo", "bianchi", "romano", "colombo", "ricci", "marino", "greco", "conti",
	"esposito", "visser", "bakker", "jansen", "hansen", "nielsen", "larsen", "andersson",
	"lindqvist", "berg", "johansson", "virtanen", "korhonen", "novak", "kowalski", "nowak",
	"ivanov", "petrov", "horvat", "popescu", "kovacs", "nagy", "volkov", "sokolov",
	"papadopoulos", "georgiou", "yilmaz", "kaya", "demir", "sahin", "celik", "haddad",
	"khalil", "mansour", "nasser", "saleh", "farouk", "aziz", "hosseini", "rahimi",
	"karimi", "tehrani", "cohen", "levi", "mizrahi", "friedman", "patel", "sharma",
	"singh", "kumar", "gupta", "reddy", "iyer", "nair", "rao", "mehta",
	"joshi", "chopra", "wang", "li", "zhang", "liu", "chen", "yang",
	"huang", "zhao", "wu", "zhou", "lin", "xu", "sun", "guo",
	"tanaka", "sato", "suzuki", "takahashi", "watanabe", "ito", "yamamoto", "nakamura",
	"kobayashi", "kato", "kim", "lee", "park", "choi", "jung", "kang",
	"yoon", "nguyen", "tran", "pham", "hoang", "vu", "reyes", "cruz",
	"bautista", "ramos", "villanueva", "wijaya", "santoso", "hidayat", "okafor", "adeyemi",
	"mensah", "okeke", "mwangi", "otieno", "nkosi", "dlamini", "banda", "diallo",
	"traore", "kamau", "boateng", "owusu", "eze", "osei", "ndlovu", "tesfaye",
	"macdonald", "walsh", "byrne", "ryan", "fraser", "kealoha",
}

// famous lists the pairs of firstNames and surnames that name a well-known
// person. Generate draws again when it lands on one, so a box is not named
// after a public figure. The list can't be complete; it holds the pairs a
// reader would recognize.
var famous = [...]string{
	"alice_cooper", "alice_walker", "amy_adams", "amy_cooper",
	"amy_lee", "ben_johnson", "bob_ross", "brian_johnson",
	"chloe_kim", "chris_brown", "chris_cooper", "chris_evans",
	"chris_martin", "david_gray", "david_mitchell", "david_ortiz",
	"david_silva", "diego_costa", "diego_garcia", "diego_rivera",
	"emma_roberts", "george_lopez", "george_martin", "grace_kelly",
	"henry_ford", "henry_hill", "isla_fisher", "jack_johnson",
	"jack_ryan", "james_brown", "james_cook", "james_hunt",
	"james_rodriguez", "james_stewart", "james_taylor", "jason_lee",
	"jisoo_kim", "john_adams", "john_carter", "john_ford",
	"john_hughes", "john_lewis", "john_roberts", "lucy_liu",
	"luis_alvarez", "mark_kelly", "michael_collins", "michael_johnson",
	"michael_scott", "moussa_traore", "nora_roberts", "paul_graham",
	"paul_ryan", "paul_walker", "pedro_martinez", "peter_parker",
	"rachel_green", "sam_adams", "sam_smith", "sanjay_gupta",
	"sean_hayes", "sergio_garcia", "sergio_ramos", "tom_baker",
	"tom_ford", "will_rogers", "will_smith", "will_turner",
}

// Generate returns a random handle formatted as "first_last".
func Generate() (string, error) {
	return generate(rand.Reader)
}

// Count returns how many handles Generate can give.
func Count() int {
	return len(firstNames)*len(surnames) - len(famous)
}

func generate(reader io.Reader) (string, error) {
	for {
		first, err := randomItem(reader, firstNames[:])
		if err != nil {
			return "", fmt.Errorf("select first name: %w", err)
		}
		last, err := randomItem(reader, surnames[:])
		if err != nil {
			return "", fmt.Errorf("select surname: %w", err)
		}
		if name := first + "_" + last; !slices.Contains(famous[:], name) {
			return name, nil
		}
	}
}

func randomItem(reader io.Reader, items []string) (string, error) {
	// Discard values outside the largest evenly divisible byte range to avoid
	// modulo bias. Both lists stay under 256 entries.
	limit := 256 - 256%len(items)
	for {
		var value [1]byte
		if _, err := io.ReadFull(reader, value[:]); err != nil {
			return "", err
		}
		if int(value[0]) < limit {
			return items[int(value[0])%len(items)], nil
		}
	}
}
