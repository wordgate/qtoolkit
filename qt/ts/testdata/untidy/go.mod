module example.com/untidy

go 1.26.0

require example.com/b v0.0.0

require example.com/c v0.1.0 // indirect

replace (
	example.com/b => ./b
	example.com/c => ./c
)
